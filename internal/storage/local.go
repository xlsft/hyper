// Package storage builds local copy-on-write disks and NoCloud seed images.
package storage

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

var (
	ErrNotFound  = errors.New("storage object not found")
	ErrConflict  = errors.New("storage already exists or is not owned by Hyper")
	ErrInvalid   = errors.New("invalid storage request or image")
	instanceName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	imageName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
)

// Local requires an absolute, operator-controlled root. Only Hyper may write
// instances/. Base images must remain immutable while referenced by any overlay.
type Local struct {
	Root  string
	files *fileOps
}

// Keep filesystem failures injectable per volume store, including on CI where
// a privileged runner can bypass directory permissions.
type fileOps struct {
	Lstat     func(string) (fs.FileInfo, error)
	Open      func(string) (*os.File, error)
	ReadDir   func(string) ([]fs.DirEntry, error)
	MkdirTemp func(string, string) (string, error)
	Chmod     func(string, fs.FileMode) error
	Remove    func(string) error
	WriteFile func(string, []byte, fs.FileMode) error
	Rename    func(string, string) error
}

func (l Local) fs() fileOps {
	if l.files != nil {
		return *l.files
	}
	return fileOps{
		Lstat: os.Lstat, Open: os.Open, ReadDir: os.ReadDir,
		MkdirTemp: os.MkdirTemp, Chmod: os.Chmod, Remove: os.Remove,
		WriteFile: os.WriteFile, Rename: os.Rename,
	}
}

const (
	diskName    = "disk.qcow2"
	seedName    = "seed.iso"
	marker      = ".hyper-volume"
	defaultData = `#cloud-config
disable_root: true
ssh_pwauth: false
users: []
bootcmd:
  - [systemctl, mask, --now, ssh.socket, ssh.service, sshd.service]
`
	network = `version: 2
ethernets:
  uplink:
    match:
      name: 'e*'
    dhcp4: true
`
)

func (l Local) dir(name string) (string, error) {
	if !filepath.IsAbs(l.Root) {
		return "", ErrInvalid
	}
	path := filepath.Join(l.Root, name)
	info, err := l.fs().Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", ErrConflict
	}
	return path, nil
}

// Images lists standalone QCOW2 images, excluding incomplete files and symlinks.
func (l Local) Images() ([]string, error) {
	root, err := l.dir("images")
	if err != nil {
		return nil, err
	}
	entries, err := l.fs().ReadDir(root)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".qcow2")
		if !ok || !imageName.MatchString(id) || !entry.Type().IsRegular() {
			continue
		}
		_, _, err := l.inspect(filepath.Join(root, entry.Name()), true)
		if errors.Is(err, ErrInvalid) || errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// Read the stable QCOW2 header prefix without taking QEMU's writer lock.
// Allocated bytes count blocks of the overlay only, excluding its shared base.
func (l Local) inspect(path string, base bool) (uint64, uint64, error) {
	info, err := l.fs().Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, 0, ErrNotFound
	}
	if err != nil {
		return 0, 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, 0, ErrInvalid
	}
	f, err := l.fs().Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	var header [32]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return 0, 0, fmt.Errorf("%w: QCOW2 header: %w", ErrInvalid, err)
	}
	version := binary.BigEndian.Uint32(header[4:])
	size := binary.BigEndian.Uint64(header[24:])
	if string(header[:4]) != "QFI\xfb" || (version != 2 && version != 3) || size == 0 || (base && binary.BigEndian.Uint64(header[8:]) != 0) {
		return 0, 0, ErrInvalid
	}
	return uint64(info.Sys().(*syscall.Stat_t).Blocks) * 512, size, nil
}

func run(ctx context.Context, dir, program string, args ...string) error {
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = dir
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s: %w", program, err)
	}
	return nil
}

// Create publishes the disk and seed together. Nonempty userData is trusted
// guest bootstrap code supplied by the embedding application.
func (l Local) Create(ctx context.Context, id, imageID string, diskGiB uint32, userData []byte) (string, string, error) {
	if !instanceName.MatchString(id) || !imageName.MatchString(imageID) || diskGiB == 0 {
		return "", "", ErrInvalid
	}
	images, err := l.dir("images")
	if err != nil {
		return "", "", err
	}
	base := filepath.Join(images, imageID+".qcow2")
	_, size, err := l.inspect(base, true)
	if err != nil {
		return "", "", err
	}
	if uint64(diskGiB)<<30 < size {
		return "", "", fmt.Errorf("%w: disk smaller than base image", ErrInvalid)
	}
	if err := os.MkdirAll(filepath.Join(l.Root, "instances"), 0711); err != nil {
		return "", "", err
	}
	root, err := l.dir("instances")
	if err != nil {
		return "", "", err
	}
	dst := filepath.Join(root, id)
	if _, err := l.fs().Lstat(dst); err == nil {
		return "", "", ErrConflict
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", "", err
	}
	stage, err := l.fs().MkdirTemp(root, ".create-")
	if err != nil {
		return "", "", err
	}
	defer os.RemoveAll(stage)
	if err := run(ctx, stage, "qemu-img", "create", "-f", "qcow2", "-F", "qcow2", "-b", base, diskName, fmt.Sprintf("%dG", diskGiB)); err != nil {
		return "", "", err
	}
	if len(userData) == 0 {
		userData = []byte(defaultData)
	}
	inputs := map[string][]byte{
		"user-data":      userData,
		"meta-data":      []byte(fmt.Sprintf("instance-id: 'hyper-%s'\nlocal-hostname: '%s'\n", id, id)),
		"network-config": []byte(network),
	}
	for name, body := range inputs {
		if err := l.fs().WriteFile(filepath.Join(stage, name), body, 0600); err != nil {
			return "", "", err
		}
	}
	if err := run(ctx, stage, "genisoimage", "-output", seedName, "-volid", "cidata", "-joliet", "-rock", "user-data", "meta-data", "network-config"); err != nil {
		return "", "", err
	}
	for name := range inputs {
		if err := l.fs().Remove(filepath.Join(stage, name)); err != nil {
			return "", "", err
		}
	}
	for _, name := range []string{diskName, seedName} {
		if err := l.fs().Chmod(filepath.Join(stage, name), 0600); err != nil {
			return "", "", err
		}
	}
	if err := l.fs().WriteFile(filepath.Join(stage, marker), []byte(id), 0600); err != nil {
		return "", "", err
	}
	// Allow libvirt's per-domain DAC ownership changes to grant access to the
	// disk and seed while keeping directory contents private.
	if err := l.fs().Chmod(stage, 0711); err != nil {
		return "", "", err
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if err := l.fs().Rename(stage, dst); err != nil {
		if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTEMPTY) {
			return "", "", ErrConflict
		}
		return "", "", err
	}
	return filepath.Join(dst, diskName), filepath.Join(dst, seedName), nil
}

func (l Local) owned(id string) (string, error) {
	if !instanceName.MatchString(id) {
		return "", ErrInvalid
	}
	root, err := l.dir("instances")
	if err != nil {
		return "", err
	}
	dir := filepath.Join(root, id)
	info, err := l.fs().Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", ErrConflict
	}
	path := filepath.Join(dir, marker)
	mark, err := l.fs().Lstat(path)
	if err != nil || !mark.Mode().IsRegular() || mark.Size() != int64(len(id)) {
		return "", ErrConflict
	}
	contents, err := os.ReadFile(path)
	if err != nil || string(contents) != id {
		return "", ErrConflict
	}
	return dir, nil
}

// Usage reports host allocation and virtual capacity in bytes, including for
// running instances. Filesystem usage inside the guest is a separate metric.
func (l Local) Usage(id string) (uint64, uint64, error) {
	dir, err := l.owned(id)
	if err != nil {
		return 0, 0, err
	}
	return l.inspect(filepath.Join(dir, diskName), false)
}

// Remove requires the caller to have detached the volume and serialized VM
// lifecycle operations. Refuse any unexpected files even in a marked directory.
func (l Local) Remove(id string) error {
	dir, err := l.owned(id)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	entries, err := l.fs().ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case diskName, seedName, marker:
		default:
			return ErrConflict
		}
		if !entry.Type().IsRegular() {
			return ErrConflict
		}
	}
	for _, name := range []string{seedName, diskName, marker} {
		if err := l.fs().Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return l.fs().Remove(dir)
}
