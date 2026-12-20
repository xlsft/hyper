// Package compute manages Hyper's persistent KVM domains on a local libvirt node.
package compute

import (
	"context"
	"crypto/rand"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"text/template"
)

var (
	// ErrNotFound also covers foreign domains to avoid exposing their details.
	ErrNotFound = errors.New("instance not found")
	// ErrConflict identifies a duplicate name or an incompatible lifecycle state.
	ErrConflict = errors.New("instance conflict")
)

const prefix = "hyper-"

var validID = regexp.MustCompile("^[a-z0-9][a-z0-9-]{0,62}$")

// Driver uses the system libvirt socket. Its zero value is ready to use.
type Driver struct{}

// Stats contains cumulative CPU time and root disk I/O since start, and current
// guest memory use (QEMU RSS until the balloon driver reports guest statistics).
type Stats struct {
	CPUTimeNS      uint64
	MemoryBytes    uint64
	DiskReadBytes  uint64
	DiskWriteBytes uint64
}

func virsh(ctx context.Context, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "virsh", append([]string{"-c", "qemu:///system"}, args...)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err == nil {
		return strings.TrimSpace(string(out)), nil
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		msg := strings.TrimSpace(string(exit.Stderr))
		switch {
		case strings.Contains(msg, "Domain not found"), strings.Contains(msg, "failed to get domain"):
			return "", ErrNotFound
		case strings.Contains(msg, "already exists"), strings.Contains(msg, "already active"),
			strings.Contains(msg, "domain is not running"), strings.Contains(msg, "domain is already running"):
			return "", ErrConflict
		}
		return "", fmt.Errorf("virsh %s: %s", args[0], msg)
	}
	return "", err
}

// A name is not proof of ownership. Check private XML metadata and address
// subsequent actions by UUID so name reuse cannot redirect an operation.
func ownedUUID(ctx context.Context, id string) (string, error) {
	if !validID.MatchString(id) {
		return "", ErrNotFound
	}
	body, err := virsh(ctx, "", "dumpxml", prefix+id)
	if err != nil {
		return "", err
	}
	var domain struct {
		Name     string `xml:"name"`
		UUID     string `xml:"uuid"`
		Metadata struct {
			Instance struct {
				ID string `xml:"id,attr"`
			} `xml:"urn:xlsft:hyper:v1 instance"`
		} `xml:"metadata"`
	}
	if err := xml.Unmarshal([]byte(body), &domain); err != nil {
		return "", fmt.Errorf("decode domain: %w", err)
	}
	if domain.Name != prefix+id || domain.Metadata.Instance.ID != id || domain.UUID == "" {
		return "", ErrNotFound
	}
	return domain.UUID, nil
}

// Cloud images may use ttyS0 as their only console. Provide the device
// without publishing a login endpoint or persisting guest output.
var definition = template.Must(template.New("domain").Parse(`<domain type="kvm">
  <name>hyper-{{.ID}}</name>
  <uuid>{{.UUID}}</uuid>
  <metadata><hyper:instance xmlns:hyper="urn:xlsft:hyper:v1" id="{{.ID}}"/></metadata>
  <memory unit="MiB">{{.Memory}}</memory>
  <vcpu>{{.CPU}}</vcpu>
  <os><type arch="x86_64" machine="q35">hvm</type><boot dev="hd"/></os>
  <features><acpi/><apic/></features>
  <cpu mode="host-model"/>
  <devices>
    <disk type="file" device="disk">
      <driver name="qemu" type="qcow2" discard="unmap" error_policy="stop"/>
      <source file="{{.Disk | html}}"/>
      <target dev="vda" bus="virtio"/>
    </disk>
    <disk type="file" device="disk">
      <driver name="qemu" type="raw"/>
      <source file="{{.Seed | html}}"/>
      <target dev="vdb" bus="virtio"/>
      <readonly/>
    </disk>
    <interface type="network"><source network="default"/><model type="virtio"/></interface>
    <serial type="null"><target port="0"/></serial>
    <memballoon model="virtio"><stats period="5"/></memballoon>
  </devices>
</domain>`))

func domainXML(id, disk, seed string, vcpu, ramMiB uint32) (string, error) {
	if !validID.MatchString(id) || !filepath.IsAbs(disk) || !filepath.IsAbs(seed) || vcpu == 0 || ramMiB == 0 {
		return "", errors.New("invalid domain settings")
	}
	// Supply a fresh UUID to prevent virsh define from updating an existing
	// domain that happens to have the requested name.
	var b [16]byte
	rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	uuid := fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	var body strings.Builder
	err := definition.Execute(&body, struct {
		ID, UUID, Disk, Seed string
		CPU, Memory          uint32
	}{id, uuid, disk, seed, vcpu, ramMiB})
	return body.String(), err
}

// Define registers a powered-off domain using a prepared QCOW2 disk and seed ISO.
func (Driver) Define(ctx context.Context, id, disk, seed string, vcpu, ramMiB uint32) error {
	body, err := domainXML(id, disk, seed, vcpu, ramMiB)
	if err != nil {
		return err
	}
	_, err = virsh(ctx, body, "define", "/dev/stdin", "--validate")
	return err
}

// List returns Hyper instance IDs including powered-off instances.
func (Driver) List(ctx context.Context) ([]string, error) {
	out, err := virsh(ctx, "", "list", "--all", "--name")
	if err != nil {
		return nil, err
	}
	var ids []string
	for name := range strings.Lines(out) {
		id, ok := strings.CutPrefix(strings.TrimSpace(name), prefix)
		if !ok {
			continue
		}
		_, err := ownedUUID(ctx, id)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func action(ctx context.Context, id, command string) (string, error) {
	uuid, err := ownedUUID(ctx, id)
	if err != nil {
		return "", err
	}
	return virsh(ctx, "", command, uuid)
}

// Start powers on an existing instance.
func (Driver) Start(ctx context.Context, id string) error {
	_, err := action(ctx, id, "start")
	return err
}

// Stop requests asynchronous guest shutdown or immediate power off with force.
func (Driver) Stop(ctx context.Context, id string, force bool) error {
	command := "shutdown"
	if force {
		command = "destroy"
	}
	_, err := action(ctx, id, command)
	return err
}

// Status reports libvirt's untranslated state, such as "running" or "shut off".
func (Driver) Status(ctx context.Context, id string) (string, error) {
	return action(ctx, id, "domstate")
}

// Delete unregisters an inactive instance. Its files belong to the storage driver.
func (Driver) Delete(ctx context.Context, id string) error {
	uuid, err := ownedUUID(ctx, id)
	if err != nil {
		return err
	}
	state, err := virsh(ctx, "", "domstate", uuid)
	if err != nil {
		return err
	}
	if state != "shut off" {
		return ErrConflict
	}
	_, err = virsh(ctx, "", "undefine", uuid)
	return err
}

// Metrics reads libvirt CPU, balloon and root block counters.
func (Driver) Metrics(ctx context.Context, id string) (Stats, error) {
	uuid, err := ownedUUID(ctx, id)
	if err != nil {
		return Stats{}, err
	}
	out, err := virsh(ctx, "", "domstats", "--cpu-total", "--vcpu", "--balloon", "--block", uuid)
	if err != nil {
		return Stats{}, err
	}
	return parseStats(out)
}

func parseStats(out string) (Stats, error) {
	var root string
	values := make(map[string]uint64)
	for line := range strings.Lines(out) {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(key, "block.") && strings.HasSuffix(key, ".name") && val == "vda" {
			root = strings.TrimSuffix(key, "name")
		}
		if n, err := strconv.ParseUint(val, 10, 64); err == nil {
			values[key] = n
		}
	}
	cpu, ok := values["cpu.time"]
	if !ok {
		// Some container hosts do not expose per-domain cgroup totals.
		for key, n := range values {
			if strings.HasPrefix(key, "vcpu.") && strings.HasSuffix(key, ".time") {
				cpu += n
				ok = true
			}
		}
		if !ok {
			return Stats{}, ErrConflict
		}
	}
	memory := values["balloon.rss"]
	if usable, ok := values["balloon.usable"]; ok && values["balloon.available"] >= usable {
		memory = values["balloon.available"] - usable
	}
	return Stats{CPUTimeNS: cpu, MemoryBytes: memory * 1024,
		DiskReadBytes: values[root+"rd.bytes"], DiskWriteBytes: values[root+"wr.bytes"]}, nil
}
