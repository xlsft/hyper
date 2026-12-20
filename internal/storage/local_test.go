package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0700); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) Local {
	t.Helper()
	root := t.TempDir()
	images := filepath.Join(root, "images")
	if err := os.Mkdir(images, 0755); err != nil {
		t.Fatal(err)
	}
	header := make([]byte, 104)
	copy(header, "QFI\xfb")
	binary.BigEndian.PutUint32(header[4:], 3)
	binary.BigEndian.PutUint64(header[24:], 2<<30)
	write(t, filepath.Join(images, "base.qcow2"), header)
	return Local{Root: root}
}

func fakeTools(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	write(t, filepath.Join(bin, "qemu-img"), []byte(`#!/bin/sh
set -eu
[ "$1" = create ]
[ "$6" = -b ]
[ "$9" = 2G ]
cp "$7" "$8"
`))
	write(t, filepath.Join(bin, "genisoimage"), []byte(`#!/bin/sh
set -eu
[ "$4" = cidata ]
cat user-data meta-data network-config > "$2"
`))
	return bin
}

func TestLocalLifecycle(t *testing.T) {
	fakeTools(t)
	l := fixture(t)
	for _, data := range []string{"", "#cloud-config\npackages: [git]\n"} {
		disk, seed, err := l.Create(t.Context(), "demo", "base", 2, []byte(data))
		if err != nil {
			t.Fatal(err)
		}
		contents, err := os.ReadFile(seed)
		if err != nil {
			t.Fatal(err)
		}
		if data == "" {
			data = defaultData
		}
		if !strings.HasPrefix(string(contents), data) || !strings.Contains(string(contents), "dhcp4: true") {
			t.Fatalf("seed content mismatch: %s", contents)
		}
		entries, err := os.ReadDir(filepath.Dir(disk))
		if err != nil || len(entries) != 3 {
			t.Fatalf("unexpected volume contents: %v %v", entries, err)
		}
		if _, _, err := l.Create(t.Context(), "demo", "base", 2, nil); !errors.Is(err, ErrConflict) {
			t.Fatal(err)
		}
		allocated, size, err := l.Usage("demo")
		if err != nil || allocated >= size || size != 2<<30 {
			t.Fatalf("usage: %d %d %v", allocated, size, err)
		}
		for range 2 {
			if err := l.Remove("demo"); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := l.Usage("demo"); !errors.Is(err, ErrNotFound) {
			t.Fatal(err)
		}
	}
}

func TestRejectUnsafeStorage(t *testing.T) {
	l := fixture(t)
	root := filepath.Join(l.Root, "images")
	write(t, filepath.Join(root, "raw.qcow2"), []byte("not QCOW2"))
	if err := os.Symlink("base.qcow2", filepath.Join(root, "link.qcow2")); err != nil {
		t.Fatal(err)
	}
	ids, err := l.Images()
	if err != nil || !slices.Equal(ids, []string{"base"}) {
		t.Fatalf("images: %v, %v", ids, err)
	}
	for _, image := range []string{"raw", "link", "../images/base", "bad,id"} {
		if _, _, err := l.Create(t.Context(), "demo", image, 2, nil); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%s: %v", image, err)
		}
	}
	if _, _, err := l.Create(t.Context(), "demo", "base", 1, nil); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	if err := l.Remove("../images"); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	dir := filepath.Join(l.Root, "instances", "other")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := l.Remove("other"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, marker), []byte("other"))
	write(t, filepath.Join(dir, "unrelated"), nil)
	if err := l.Remove("other"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "unrelated")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", filepath.Join(l.Root, "instances", "link")); err != nil {
		t.Fatal(err)
	}
	if err := l.Remove("link"); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
}

func TestFailedCreationLeavesNoVolume(t *testing.T) {
	bin := fakeTools(t)
	l := fixture(t)
	write(t, filepath.Join(bin, "genisoimage"), []byte("#!/bin/sh\nexit 1\n"))
	if _, _, err := l.Create(t.Context(), "demo", "base", 2, nil); err == nil {
		t.Fatal("expected seed failure")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := l.Create(ctx, "demo", "base", 2, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(l.Root, "instances"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("staging leaked: %v %v", entries, err)
	}
}

func TestRealTools(t *testing.T) {
	for _, tool := range []string{"qemu-img", "genisoimage"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("requires " + tool)
		}
	}
	l := fixture(t)
	if err := run(t.Context(), filepath.Join(l.Root, "images"), "qemu-img", "create", "-f", "qcow2", "real.qcow2", "1G"); err != nil {
		t.Fatal(err)
	}
	disk, _, err := l.Create(t.Context(), "smoke", "real", 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), l.Root, "qemu-img", "check", disk); err != nil {
		t.Fatal(err)
	}
	_, size, err := l.Usage("smoke")
	if err != nil || size != 2<<30 {
		t.Fatalf("capacity: %d, %v", size, err)
	}
}
