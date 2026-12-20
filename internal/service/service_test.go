package service

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"connectrpc.com/connect"
	v1 "github.com/xlsft/hyper/gen/hyper/v1"
	"github.com/xlsft/hyper/gen/hyper/v1/hyperv1connect"
	"github.com/xlsft/hyper/internal/compute"
)

type testDomains struct {
	domains
	exists    bool
	defineErr error
}

func (d *testDomains) Status(context.Context, string) (string, error) {
	if !d.exists {
		return "", compute.ErrNotFound
	}
	return "shut off", nil
}
func (d *testDomains) Define(context.Context, string, string, string, uint32, uint32) error {
	d.exists = d.defineErr == nil
	return d.defineErr
}
func (d *testDomains) Delete(context.Context, string) error { return compute.ErrConflict }

type testVolumes struct {
	volumes
	creates, removes int
}

func (v *testVolumes) Create(context.Context, string, string, uint32, []byte) (string, string, error) {
	v.creates++
	return "/disk", "/seed", nil
}
func (v *testVolumes) Remove(string) error { v.removes++; return nil }

func TestLifecycle(t *testing.T) {
	ctx := t.Context()
	d, v := &testDomains{}, &testVolumes{}
	node := New(d, v)
	_, handler := hyperv1connect.NewHyperServiceHandler(node)
	server := httptest.NewServer(handler)
	defer server.Close()
	client := hyperv1connect.NewHyperServiceClient(server.Client(), server.URL)
	request := connect.NewRequest(&v1.CreateInstanceRequest{Id: "vm", ImageId: "base", Vcpu: 2, RamMib: 1024, DiskGib: 10})
	release, err := node.acquire("vm")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateInstance(ctx, request); connect.CodeOf(err) != connect.CodeAborted {
		t.Fatal(err)
	}
	release()
	d.defineErr = errors.New("libvirt unavailable")
	if _, err := client.CreateInstance(ctx, request); connect.CodeOf(err) != connect.CodeInternal || v.removes != 1 {
		t.Fatalf("rollback: %v %+v", err, v)
	}
	d.defineErr = nil
	result, err := client.CreateInstance(ctx, request)
	if err != nil || result.Msg.Instance.State != "shut off" {
		t.Fatalf("create: %v %v", result, err)
	}
	if _, err = client.CreateInstance(ctx, request); connect.CodeOf(err) != connect.CodeAlreadyExists || v.creates != 2 {
		t.Fatal("duplicate overwrote disk")
	}
	if _, err = client.DeleteInstance(ctx, connect.NewRequest(&v1.DeleteInstanceRequest{Id: "vm"})); connect.CodeOf(err) != connect.CodeFailedPrecondition || v.removes != 1 {
		t.Fatal("deleted disk on conflict")
	}
}
