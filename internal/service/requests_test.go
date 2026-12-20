package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"connectrpc.com/connect"
	v1 "github.com/xlsft/hyper/gen/hyper/v1"
	"github.com/xlsft/hyper/internal/compute"
	"github.com/xlsft/hyper/internal/storage"
)

type inventory struct {
	domains
	listErr, statusErr, metricsErr error
}

func (d inventory) List(context.Context) ([]string, error) { return []string{"gone", "vm"}, d.listErr }
func (d inventory) Status(_ context.Context, id string) (string, error) {
	if id == "gone" {
		return "", fmt.Errorf("lookup: %w", compute.ErrNotFound)
	}
	return "running", d.statusErr
}
func (d inventory) Metrics(context.Context, string) (compute.Stats, error) {
	return compute.Stats{CPUTimeNS: 1<<54 + 1, MemoryBytes: 1024, DiskReadBytes: 2048, DiskWriteBytes: 4096}, d.metricsErr
}

type catalog struct {
	volumes
	imageErr, usageErr error
}

func (c catalog) Images() ([]string, error)            { return []string{"debian"}, c.imageErr }
func (c catalog) Usage(string) (uint64, uint64, error) { return 8192, 1 << 36, c.usageErr }

func checkCode(t *testing.T, err error, code connect.Code) {
	t.Helper()
	if err == nil || connect.CodeOf(err) != code {
		t.Fatalf("got %v, want %v", err, code)
	}
}

func TestInventory(t *testing.T) {
	ctx := t.Context()
	d, c := &inventory{}, &catalog{}
	n := New(d, c)
	images, err := n.ListImages(ctx, connect.NewRequest(&v1.ListImagesRequest{}))
	if err != nil || len(images.Msg.ImageIds) != 1 || images.Msg.ImageIds[0] != "debian" {
		t.Fatalf("images: %v %v", images, err)
	}
	c.imageErr = errors.New("private mount /secret")
	_, err = n.ListImages(ctx, connect.NewRequest(&v1.ListImagesRequest{}))
	checkCode(t, err, connect.CodeInternal)
	if strings.Contains(err.Error(), "/secret") {
		t.Fatal("public error includes backend path")
	}

	list := connect.NewRequest(&v1.ListInstancesRequest{})
	instances, err := n.ListInstances(ctx, list)
	if err != nil || len(instances.Msg.Instances) != 1 || instances.Msg.Instances[0].Id != "vm" || instances.Msg.Instances[0].State != "running" {
		t.Fatalf("retain guests that still exist: %v %v", instances, err)
	}
	one, err := n.GetInstance(ctx, connect.NewRequest(&v1.GetInstanceRequest{Id: "vm"}))
	if err != nil || one.Msg.Instance.Id != "vm" || one.Msg.Instance.State != "running" {
		t.Fatalf("lookup: %v %v", one, err)
	}
	_, err = n.GetInstance(ctx, connect.NewRequest(&v1.GetInstanceRequest{Id: "gone"}))
	checkCode(t, err, connect.CodeNotFound)
	d.statusErr = errors.New("libvirt unavailable")
	_, err = n.ListInstances(ctx, list)
	checkCode(t, err, connect.CodeInternal)
	d.listErr = context.DeadlineExceeded
	_, err = n.ListInstances(ctx, list)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("list deadline: %v", err)
	}
}

func TestMetrics(t *testing.T) {
	ctx := t.Context()
	d, c := &inventory{}, &catalog{}
	n := New(d, c)
	req := connect.NewRequest(&v1.GetMetricsRequest{Id: "vm"})
	result, err := n.GetMetrics(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	m := result.Msg
	if m.CpuTimeNs != 1<<54+1 || m.MemoryBytes != 1024 || m.DiskReadBytes != 2048 || m.DiskWriteBytes != 4096 || m.AllocatedBytes != 8192 || m.CapacityBytes != 1<<36 {
		t.Fatalf("metrics: %v", m)
	}
	c.usageErr = storage.ErrNotFound
	_, err = n.GetMetrics(ctx, req)
	checkCode(t, err, connect.CodeNotFound)
	d.metricsErr = context.Canceled
	_, err = n.GetMetrics(ctx, req)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("metrics cancellation: %v", err)
	}
}

type lifecycle struct {
	domains
	entered                      chan struct{}
	resume                       chan struct{}
	startErr, stopErr, deleteErr error
	forced                       bool
}

func (d *lifecycle) Start(ctx context.Context, id string) error {
	if id == "busy" {
		close(d.entered)
		select {
		case <-d.resume:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return d.startErr
}
func (d *lifecycle) Stop(_ context.Context, _ string, force bool) error {
	d.forced = force
	return d.stopErr
}
func (d *lifecycle) Delete(context.Context, string) error { return d.deleteErr }

type diskOperations struct {
	testVolumes
	createErr, removeErr error
}

func (v *diskOperations) Create(ctx context.Context, id, image string, size uint32, data []byte) (string, string, error) {
	if v.createErr != nil {
		return "", "", v.createErr
	}
	return v.testVolumes.Create(ctx, id, image, size, data)
}
func (v *diskOperations) Remove(string) error { v.removes++; return v.removeErr }

func TestConcurrentOperations(t *testing.T) {
	ctx := t.Context()
	d := &lifecycle{entered: make(chan struct{}), resume: make(chan struct{})}
	n := New(d, &testVolumes{})
	done := make(chan error, 1)
	start := func(id string) error {
		_, err := n.StartInstance(ctx, connect.NewRequest(&v1.StartInstanceRequest{Id: id}))
		return err
	}
	go func() { done <- start("busy") }()
	select {
	case <-d.entered:
	case err := <-done:
		t.Fatalf("start ended early: %v", err)
	}
	checkCode(t, start("busy"), connect.CodeAborted)
	_, err := n.StopInstance(ctx, connect.NewRequest(&v1.StopInstanceRequest{Id: "busy"}))
	checkCode(t, err, connect.CodeAborted)
	_, err = n.DeleteInstance(ctx, connect.NewRequest(&v1.DeleteInstanceRequest{Id: "busy"}))
	checkCode(t, err, connect.CodeAborted)
	if err := start("other"); err != nil {
		t.Fatal(err)
	}
	close(d.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := n.StopInstance(ctx, connect.NewRequest(&v1.StopInstanceRequest{Id: "busy", Force: true})); err != nil || !d.forced {
		t.Fatalf("force stop after start: %v", err)
	}
}

func TestLifecycleFailures(t *testing.T) {
	ctx := t.Context()
	d := &lifecycle{startErr: compute.ErrNotFound, stopErr: compute.ErrConflict}
	v := &diskOperations{removeErr: storage.ErrConflict}
	n := New(d, v)
	_, err := n.StartInstance(ctx, connect.NewRequest(&v1.StartInstanceRequest{Id: "../vm"}))
	checkCode(t, err, connect.CodeInvalidArgument)
	_, err = n.StartInstance(ctx, connect.NewRequest(&v1.StartInstanceRequest{Id: "vm"}))
	checkCode(t, err, connect.CodeNotFound)
	_, err = n.StopInstance(ctx, connect.NewRequest(&v1.StopInstanceRequest{Id: "vm"}))
	checkCode(t, err, connect.CodeFailedPrecondition)
	req := connect.NewRequest(&v1.DeleteInstanceRequest{Id: "vm"})
	_, err = n.DeleteInstance(ctx, req)
	checkCode(t, err, connect.CodeFailedPrecondition)
	v.removeErr = nil
	if _, err = n.DeleteInstance(ctx, req); err != nil || v.removes != 2 {
		t.Fatalf("disk removal: %v, attempts %d", err, v.removes)
	}
}

type uncertainDomain struct {
	domains
	cancel    context.CancelFunc
	attempted bool
	probeErr  error
}

func (d *uncertainDomain) Status(context.Context, string) (string, error) {
	if d.attempted {
		return "", d.probeErr
	}
	return "", compute.ErrNotFound
}
func (d *uncertainDomain) Define(context.Context, string, string, string, uint32, uint32) error {
	d.attempted = true
	if d.cancel != nil {
		d.cancel()
		return context.Canceled
	}
	return compute.ErrConflict
}

func TestProvisioningFailures(t *testing.T) {
	ctx := t.Context()
	req := connect.NewRequest(&v1.CreateInstanceRequest{Id: "vm", ImageId: "base", Vcpu: 1, RamMib: 512, DiskGib: 2})
	n := New(inventory{statusErr: context.DeadlineExceeded}, &testVolumes{})
	_, err := n.CreateInstance(ctx, connect.NewRequest(&v1.CreateInstanceRequest{Id: "vm"}))
	checkCode(t, err, connect.CodeInvalidArgument)
	_, err = n.CreateInstance(ctx, req)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("preflight failure: %v", err)
	}

	disks := &diskOperations{createErr: storage.ErrInvalid}
	_, err = New(&testDomains{}, disks).CreateInstance(ctx, req)
	checkCode(t, err, connect.CodeInvalidArgument)
	if disks.removes != 0 {
		t.Fatal("removed unowned disk")
	}
	for _, tc := range []struct {
		name     string
		probeErr error
		cancel   bool
		removes  int
	}{
		{"committed", nil, false, 0},
		{"ambiguous", errors.New("libvirt unavailable"), false, 0},
		{"cancelled", compute.ErrNotFound, true, 0},
		{"failed cleanup", compute.ErrNotFound, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			d := &uncertainDomain{probeErr: tc.probeErr}
			if tc.cancel {
				d.cancel = cancel
			}
			v := &diskOperations{removeErr: storage.ErrConflict}
			_, err := New(d, v).CreateInstance(ctx, req)
			if tc.cancel {
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation: %v", err)
				}
			} else {
				checkCode(t, err, connect.CodeFailedPrecondition)
			}
			if v.creates != 1 || v.removes != tc.removes {
				t.Fatalf("creates=%d removes=%d, want 1 and %d", v.creates, v.removes, tc.removes)
			}
		})
	}
}
