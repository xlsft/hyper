package compute

import (
	"context"
	"encoding/xml"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDomainXML(t *testing.T) {
	const path = "/var/lib/hyper/a&b'\".qcow2"
	body, err := domainXML("dev-api", path, "/seed.iso", 4, 1024)
	if err != nil {
		t.Fatal(err)
	}
	var domain struct {
		Disk []struct {
			Device   string    `xml:"device,attr"`
			ReadOnly *struct{} `xml:"readonly"`
			Target   struct {
				Dev string `xml:"dev,attr"`
				Bus string `xml:"bus,attr"`
			} `xml:"target"`
			Source struct {
				File string `xml:"file,attr"`
			} `xml:"source"`
		} `xml:"devices>disk"`
	}
	if err := xml.Unmarshal([]byte(body), &domain); err != nil {
		t.Fatal(err)
	}
	if len(domain.Disk) != 2 || domain.Disk[0].Source.File != path || domain.Disk[1].Source.File != "/seed.iso" {
		t.Fatal(body)
	}
	// Minimal cloud kernels may not have SATA or optical drive support.
	seed := domain.Disk[1]
	if seed.Device != "disk" || seed.Target.Bus != "virtio" || seed.Target.Dev != "vdb" || seed.ReadOnly == nil {
		t.Fatalf("expected a read-only virtio seed disk: %+v", seed)
	}
	for _, want := range []string{`type="kvm"`, "<name>hyper-dev-api</name>", "<vcpu>4</vcpu>", `<memory unit="MiB">1024`, `network="default"`, `<serial type="null">`, `<memballoon model="virtio"`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q", want)
		}
	}
	other, _ := domainXML("dev-api", path, "/seed.iso", 4, 1024)
	if body == other {
		t.Fatal("reused UUID")
	}
	for _, id := range []string{"", "../other", "-option", "with space", "Invalid", strings.Repeat("a", 64)} {
		if _, err := domainXML(id, path, "/seed.iso", 4, 1024); err == nil {
			t.Errorf("accepted %q", id)
		}
	}
}

func installVirsh(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("FAKE", dir)
	const script = `#!/bin/sh
set -eu
test "$1" = "-c" && test "$2" = "qemu:///system" && test "$LC_ALL" = C || exit 2
shift 2
if [ "${FAIL_COMMAND:-}" = "$1" ]; then
  echo "connection lost" >&2
  exit 1
fi
case "$1" in
define) cat "$2" > "$FAKE/xml"; exit ;;
list) printf "unrelated\nhyper-other\nhyper-api\n"; exit ;;
dumpxml)
  case "$2" in
    hyper-api) cat "$FAKE/xml" ;;
    hyper-other) echo '<domain><name>hyper-other</name><uuid>foreign</uuid><metadata><instance id="other"/></metadata></domain>' ;;
    *) echo "Domain not found" >&2; exit 1 ;;
  esac
  exit ;;
esac
uuid=$(sed -n 's:.*<uuid>\(.*\)</uuid>.*:\1:p' "$FAKE/xml")
case "$1" in
domstats)
  test "$*" = "domstats --cpu-total --vcpu --balloon --block $uuid" || exit 2
  printf "cpu.time=72\nballoon.rss=20\n"
  exit ;;
esac
test "$2" = "$uuid" || exit 3
case "$1" in
domstate) cat "$FAKE/state" ;;
start)
  if [ -f "$FAKE/state" ] && [ "$(cat "$FAKE/state")" = running ]; then
    echo "domain is already running" >&2
    exit 1
  fi
  echo running > "$FAKE/state" ;;
shutdown) echo "in shutdown" > "$FAKE/state" ;;
destroy) echo "shut off" > "$FAKE/state" ;;
undefine) echo deleted > "$FAKE/state" ;;
*) exit 4 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "virsh"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLifecycle(t *testing.T) {
	installVirsh(t)
	var d Driver
	ctx := t.Context()
	if err := d.Define(ctx, "api", "/disk", "/seed", 2, 2048); err != nil {
		t.Fatal(err)
	}
	ids, err := d.List(ctx)
	if err != nil || !slices.Equal(ids, []string{"api"}) {
		t.Fatalf("list: %v %v", ids, err)
	}
	for _, id := range []string{"other", "missing"} {
		if err := d.Start(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if err := d.Start(ctx, "api"); err != nil {
		t.Fatal(err)
	}
	if err := d.Start(ctx, "api"); !errors.Is(err, ErrConflict) {
		t.Fatalf("repeat start: %v", err)
	}
	if err := d.Delete(ctx, "api"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if err := d.Stop(ctx, "api", false); err != nil {
		t.Fatal(err)
	}
	if state, err := d.Status(ctx, "api"); err != nil || state != "in shutdown" {
		t.Fatalf("%s %v", state, err)
	}
	if err := d.Stop(ctx, "api", true); err != nil {
		t.Fatal(err)
	}
	if err := d.Delete(ctx, "api"); err != nil {
		t.Fatal(err)
	}
}

func TestStats(t *testing.T) {
	s, err := parseStats(`Domain: 'hyper-api'
  cpu.time=1234
  vcpu.0.time=888
  balloon.rss=99
  balloon.available=80
  balloon.usable=50
  block.0.name=vdb
  block.0.rd.bytes=100
  block.1.name=vda
  block.1.rd.bytes=200
  block.1.wr.bytes=300`)
	if err != nil || s != (Stats{1234, 30 * 1024, 200, 300}) {
		t.Fatalf("%+v %v", s, err)
	}
	s, err = parseStats("vcpu.0.time=12\nvcpu.1.time=22\nballoon.rss=99")
	if err != nil || s.MemoryBytes != 99*1024 || s.CPUTimeNS != 34 {
		t.Fatalf("%+v %v", s, err)
	}
	if _, err := parseStats("state.state=5"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}

func TestDriverUnavailable(t *testing.T) {
	var d Driver
	t.Setenv("PATH", t.TempDir())
	ctx := t.Context()
	if _, err := d.List(ctx); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("missing executable: %v", err)
	}
	if err := d.Define(ctx, "api", "disk", "/seed", 1, 512); err == nil || errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("relative disk path must fail validation before launch: %v", err)
	}
	if err := d.Delete(ctx, "--all"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unsafe ID: %v", err)
	}
	installVirsh(t)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := d.List(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request: %v", err)
	}
}

func TestBrokenDomainMetadata(t *testing.T) {
	dir := installVirsh(t)
	if err := os.WriteFile(filepath.Join(dir, "xml"), []byte("<domain>"), 0600); err != nil {
		t.Fatal(err)
	}
	var syntax *xml.SyntaxError
	if ids, err := (Driver{}).List(t.Context()); !errors.As(err, &syntax) || ids != nil {
		t.Fatalf("invalid XML should fail the inventory: %v %v", ids, err)
	}
}

func TestDomainQueries(t *testing.T) {
	dir := installVirsh(t)
	var d Driver
	ctx := t.Context()
	if err := d.Define(ctx, "api", "/disk", "/seed", 1, 512); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Metrics(ctx, "other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign domain metrics: %v", err)
	}
	if got, err := d.Metrics(ctx, "api"); err != nil || got != (Stats{CPUTimeNS: 72, MemoryBytes: 20 * 1024}) {
		t.Fatalf("metrics: %+v %v", got, err)
	}
	t.Setenv("FAIL_COMMAND", "domstats")
	if _, err := d.Metrics(ctx, "api"); err == nil || !strings.Contains(err.Error(), "virsh domstats: connection lost") {
		t.Fatalf("metrics lost: %v", err)
	}
	t.Setenv("FAIL_COMMAND", "domstate")
	if err := d.Delete(ctx, "api"); err == nil || !strings.Contains(err.Error(), "virsh domstate: connection lost") {
		t.Fatalf("delete without confirmed state: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected lifecycle change: %v", err)
	}
}
