// Package service exposes a trusted, node-local Hyper control plane.
package service

import (
	"context"
	"errors"
	"log/slog"
	"regexp"
	"sync"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/xlsft/hyper/gen/hyper/v1"
	"github.com/xlsft/hyper/internal/compute"
	"github.com/xlsft/hyper/internal/storage"
)

type domains interface {
	Define(context.Context, string, string, string, uint32, uint32) error
	List(context.Context) ([]string, error)
	Status(context.Context, string) (string, error)
	Start(context.Context, string) error
	Stop(context.Context, string, bool) error
	Delete(context.Context, string) error
	Metrics(context.Context, string) (compute.Stats, error)
}

type volumes interface {
	Images() ([]string, error)
	Create(context.Context, string, string, uint32, []byte) (string, string, error)
	Remove(string) error
	Usage(string) (uint64, uint64, error)
}

// Node serializes lifecycle transitions per instance across both transports.
type Node struct {
	vm     domains
	disks  volumes
	active sync.Map
}

// New connects the guest lifecycle to its local disk store.
func New(vm domains, disks volumes) *Node { return &Node{vm: vm, disks: disks} }

var validID = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,62}$")

func (n *Node) acquire(id string) (func(), error) {
	if !validID.MatchString(id) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid instance ID"))
	}
	if _, busy := n.active.LoadOrStore(id, true); busy {
		return nil, connect.NewError(connect.CodeAborted, errors.New("instance operation in progress"))
	}
	return func() { n.active.Delete(id) }, nil
}

func rpcError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.Is(err, compute.ErrNotFound), errors.Is(err, storage.ErrNotFound):
		return connect.NewError(connect.CodeNotFound, errors.New("instance or image not found"))
	case errors.Is(err, storage.ErrInvalid):
		return connect.NewError(connect.CodeInvalidArgument, errors.New("invalid image or disk parameters"))
	case errors.Is(err, storage.ErrConflict), errors.Is(err, compute.ErrConflict):
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("incompatible instance or disk state"))
	default:
		slog.Error("node operation failed", "error", err)
		return connect.NewError(connect.CodeInternal, errors.New("node operation failed"))
	}
}

func (n *Node) ListImages(context.Context, *connect.Request[v1.ListImagesRequest]) (*connect.Response[v1.ListImagesResponse], error) {
	images, err := n.disks.Images()
	if err != nil {
		return nil, rpcError(err)
	}
	return connect.NewResponse(&v1.ListImagesResponse{ImageIds: images}), nil
}

func (n *Node) ListInstances(ctx context.Context, _ *connect.Request[v1.ListInstancesRequest]) (*connect.Response[v1.ListInstancesResponse], error) {
	ids, err := n.vm.List(ctx)
	if err != nil {
		return nil, rpcError(err)
	}
	result := &v1.ListInstancesResponse{}
	for _, id := range ids {
		state, err := n.vm.Status(ctx, id)
		if errors.Is(err, compute.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, rpcError(err)
		}
		result.Instances = append(result.Instances, &v1.Instance{Id: id, State: state})
	}
	return connect.NewResponse(result), nil
}

func (n *Node) GetInstance(ctx context.Context, r *connect.Request[v1.GetInstanceRequest]) (*connect.Response[v1.GetInstanceResponse], error) {
	state, err := n.vm.Status(ctx, r.Msg.Id)
	if err != nil {
		return nil, rpcError(err)
	}
	return connect.NewResponse(&v1.GetInstanceResponse{Instance: &v1.Instance{Id: r.Msg.Id, State: state}}), nil
}

func (n *Node) CreateInstance(ctx context.Context, r *connect.Request[v1.CreateInstanceRequest]) (*connect.Response[v1.CreateInstanceResponse], error) {
	req := r.Msg
	unlock, err := n.acquire(req.Id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if req.Vcpu == 0 || req.RamMib == 0 || req.DiskGib == 0 || req.ImageId == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("image and positive resource limits required"))
	}
	_, err = n.vm.Status(ctx, req.Id)
	if err == nil {
		return nil, connect.NewError(connect.CodeAlreadyExists, errors.New("instance already exists"))
	}
	if !errors.Is(err, compute.ErrNotFound) {
		return nil, rpcError(err)
	}
	disk, seed, err := n.disks.Create(ctx, req.Id, req.ImageId, req.DiskGib, req.UserData)
	if err != nil {
		return nil, rpcError(err)
	}
	if err = n.vm.Define(ctx, req.Id, disk, seed, req.Vcpu, req.RamMib); err != nil {
		// libvirt can commit after the client disconnects. Retain disks if there
		// is any doubt about the outcome, including a canceled subprocess.
		if ctx.Err() == nil {
			probe, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if _, check := n.vm.Status(probe, req.Id); errors.Is(check, compute.ErrNotFound) {
				if cleanup := n.disks.Remove(req.Id); cleanup != nil {
					slog.Error("rollback failed", "id", req.Id, "error", cleanup)
				}
			}
		}
		return nil, rpcError(err)
	}
	return connect.NewResponse(&v1.CreateInstanceResponse{Instance: &v1.Instance{Id: req.Id, State: "shut off"}}), nil
}

func (n *Node) StartInstance(ctx context.Context, r *connect.Request[v1.StartInstanceRequest]) (*connect.Response[v1.StartInstanceResponse], error) {
	unlock, err := n.acquire(r.Msg.Id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err = n.vm.Start(ctx, r.Msg.Id); err != nil {
		return nil, rpcError(err)
	}
	return connect.NewResponse(&v1.StartInstanceResponse{}), nil
}

func (n *Node) StopInstance(ctx context.Context, r *connect.Request[v1.StopInstanceRequest]) (*connect.Response[v1.StopInstanceResponse], error) {
	unlock, err := n.acquire(r.Msg.Id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err = n.vm.Stop(ctx, r.Msg.Id, r.Msg.Force); err != nil {
		return nil, rpcError(err)
	}
	return connect.NewResponse(&v1.StopInstanceResponse{}), nil
}

func (n *Node) DeleteInstance(ctx context.Context, r *connect.Request[v1.DeleteInstanceRequest]) (*connect.Response[v1.DeleteInstanceResponse], error) {
	unlock, err := n.acquire(r.Msg.Id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err = n.vm.Delete(ctx, r.Msg.Id); err != nil {
		return nil, rpcError(err)
	}
	if err = n.disks.Remove(r.Msg.Id); err != nil {
		return nil, rpcError(err)
	}
	return connect.NewResponse(&v1.DeleteInstanceResponse{}), nil
}

func (n *Node) GetMetrics(ctx context.Context, r *connect.Request[v1.GetMetricsRequest]) (*connect.Response[v1.GetMetricsResponse], error) {
	stats, err := n.vm.Metrics(ctx, r.Msg.Id)
	if err != nil {
		return nil, rpcError(err)
	}
	allocated, capacity, err := n.disks.Usage(r.Msg.Id)
	if err != nil {
		return nil, rpcError(err)
	}
	return connect.NewResponse(&v1.GetMetricsResponse{CpuTimeNs: stats.CPUTimeNS, MemoryBytes: stats.MemoryBytes, DiskReadBytes: stats.DiskReadBytes, DiskWriteBytes: stats.DiskWriteBytes, AllocatedBytes: allocated, CapacityBytes: capacity}), nil
}
