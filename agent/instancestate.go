package agent

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	boxenconstants "github.com/carlmontanari/boxen/constants"
	boxenerrors "github.com/carlmontanari/boxen/errors"
	"github.com/google/uuid"
	"golang.org/x/sys/unix"
)

const (
	instanceStatePermissions = 0o644
	instanceMetadataFilename = "instance.json"
)

// runPrepareDisk creates the qcow2 overlay the VM writes to, backed by the packaged disk. The
// packaged disk stays untouched in the image layer, so starting a container does not copy the
// whole disk into the container layer. A restarted container keeps using its existing overlay,
// and so keeps the guest's changes.
func (a *Agent) runPrepareDisk(ctx context.Context) error {
	_, err := os.Stat(boxenconstants.RunDiskFilename)
	if err == nil {
		a.l.Info("reusing disk overlay from a previous start", "disk",
			boxenconstants.RunDiskFilename)

		return nil
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	return a.createOverlay(ctx, boxenconstants.RunDiskFilename, boxenconstants.DiskFilename)
}

func (a *Agent) createOverlay(ctx context.Context, overlay, backing string) error {
	a.l.Info(
		"creating disk overlay",
		"disk", overlay,
		"backingDisk", backing,
	)

	// create under a temporary name so an interrupted create is not reused on the next start
	tmpDisk := overlay + ".tmp"

	out, err := exec.CommandContext( //nolint: gosec
		ctx,
		qemuImgBinary,
		"create",
		"-q",
		"-f", "qcow2",
		"-F", "qcow2",
		"-b", backing,
		tmpDisk,
	).CombinedOutput()
	if err != nil {
		_ = os.Remove(tmpDisk)

		return fmt.Errorf(
			"%w: failed creating disk overlay: %w: %s",
			boxenerrors.ErrBoxen,
			err,
			strings.TrimSpace(string(out)),
		)
	}

	return os.Rename(tmpDisk, overlay)
}

func instanceUUIDOverride() (string, error) {
	envUUID := os.Getenv(boxenconstants.EnvClabUUID)
	if envUUID == "" {
		return "", nil
	}

	parsed, err := uuid.Parse(envUUID)
	if err != nil {
		return "", fmt.Errorf(
			"%w: invalid %s value %q: %w",
			boxenerrors.ErrBoxen,
			boxenconstants.EnvClabUUID,
			envUUID,
			err,
		)
	}

	return parsed.String(), nil
}

// runResolveInstanceUUID resolves the UUID for a run using container-local state.
func (a *Agent) runResolveInstanceUUID() error {
	overrideUUID, err := instanceUUIDOverride()
	if err != nil {
		return err
	}

	if overrideUUID != "" {
		a.p.InstanceUUID = overrideUUID

		return nil
	}

	b, err := os.ReadFile(boxenconstants.InstanceUUIDFilename)
	if err == nil {
		parsed, parseErr := uuid.Parse(strings.TrimSpace(string(b)))
		if parseErr == nil {
			a.p.InstanceUUID = parsed.String()

			return nil
		}

		a.l.Warn("ignoring invalid stored instance uuid", "error", parseErr.Error())
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	a.p.InstanceUUID = uuid.NewString()

	return os.WriteFile(
		boxenconstants.InstanceUUIDFilename,
		[]byte(a.p.InstanceUUID+"\n"),
		instanceStatePermissions,
	)
}

// lockInstanceState locks the directory inode itself, including when the same directory is
// mounted at different paths. Closing the returned descriptor releases the lock.
func lockInstanceState(path string) (*os.File, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: path must not be empty", boxenerrors.ErrBoxen)
	}

	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}

	dir := os.NewFile(uintptr(fd), path)
	err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) {
		err = fmt.Errorf("state directory is already in use: %w", err)
	}
	if err == nil {
		err = unix.Faccessat(fd, ".", unix.W_OK|unix.X_OK, unix.AT_EACCESS)
	}
	if err != nil {
		_ = dir.Close()

		return nil, err
	}

	return dir, nil
}

type instanceMetadata struct {
	BackingSHA256 string   `json:"backingSHA256"`
	DataNICMACs   []string `json:"dataNICMACs"`
	ManagementMAC string   `json:"managementMAC"`
}

// preparePersistentInstance runs under the state directory lock. Any one state file marks the
// directory as initialized; missing or invalid files in such a directory must never be replaced.
func (a *Agent) preparePersistentInstance(ctx context.Context, dir string) error {
	overlay := filepath.Join(dir, boxenconstants.RunDiskFilename)
	uuidPath := filepath.Join(dir, boxenconstants.InstanceUUIDFilename)
	metadataPath := filepath.Join(dir, instanceMetadataFilename)
	backing, err := filepath.Abs(boxenconstants.DiskFilename)
	if err != nil {
		return err
	}

	fingerprint, err := backingFingerprint(backing)
	if err != nil {
		return fmt.Errorf("fingerprinting backing disk: %w", err)
	}

	overrideUUID, err := instanceUUIDOverride()
	if err != nil {
		return err
	}

	existing, err := hasInstanceState(overlay, uuidPath, metadataPath, overlay+".tmp")
	if err != nil {
		return err
	}

	metadata := instanceMetadata{BackingSHA256: fingerprint}
	var storedUUID string
	if existing {
		metadata, storedUUID, err = readInstanceState(metadataPath, uuidPath, fingerprint)
		if err != nil {
			return err
		}

		err = verifyOverlay(ctx, overlay, backing)
	} else if err = a.createOverlay(ctx, overlay, backing); err == nil {
		storedUUID = uuid.NewString()
		err = os.WriteFile(uuidPath, []byte(storedUUID+"\n"), instanceStatePermissions)
	}
	if err != nil {
		return err
	}

	a.p.RunDisk = overlay
	a.p.InstanceUUID = storedUUID
	if overrideUUID != "" {
		a.p.InstanceUUID = overrideUUID
	}

	a.p.ResolvePersistentNICMACs(metadata.DataNICMACs, metadata.ManagementMAC)

	// Retain MACs for unused slots and leave the saved automatic management MAC alone when
	// an explicit override or legacy NAT is in use.
	data := a.p.DataNICMACs
	management := a.p.ManagementNICMAC
	if existing && len(data) <= len(metadata.DataNICMACs) &&
		(management == "" || management == metadata.ManagementMAC) {
		return nil
	}

	if len(data) > len(metadata.DataNICMACs) {
		metadata.DataNICMACs = data
	}
	if management != "" {
		metadata.ManagementMAC = management
	}

	return writeInstanceMetadata(metadataPath, metadata)
}

func hasInstanceState(paths ...string) (bool, error) {
	for _, path := range paths {
		_, err := os.Lstat(path)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}

	return false, nil
}

func backingFingerprint(path string) (string, error) {
	f, err := os.Open(path) //nolint: gosec // packaged disk path
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}

	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

func readInstanceState(
	metadataPath, uuidPath, fingerprint string,
) (instanceMetadata, string, error) {
	var metadata instanceMetadata

	data, err := os.ReadFile(metadataPath) //nolint: gosec // operator-supplied state directory
	if err != nil {
		return metadata, "", fmt.Errorf("reading instance metadata: %w", err)
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		return metadata, "", fmt.Errorf("invalid instance metadata: %w", err)
	}
	if metadata.BackingSHA256 != fingerprint {
		return metadata, "", fmt.Errorf(
			"%w: backing disk fingerprint mismatch",
			boxenerrors.ErrBoxen,
		)
	}

	macs := metadata.DataNICMACs
	if metadata.ManagementMAC != "" {
		macs = slices.Concat(macs, []string{metadata.ManagementMAC})
	}
	for _, mac := range macs {
		parsed, err := net.ParseMAC(mac)
		if err != nil || len(parsed) != 6 {
			return metadata, "", fmt.Errorf("%w: invalid stored MAC %q", boxenerrors.ErrBoxen, mac)
		}
	}

	b, err := os.ReadFile(uuidPath) //nolint: gosec // operator-supplied state directory
	if err != nil {
		return metadata, "", fmt.Errorf("reading instance UUID: %w", err)
	}
	id, err := uuid.Parse(strings.TrimSpace(string(b)))
	if err != nil {
		return metadata, "", fmt.Errorf("invalid stored instance UUID: %w", err)
	}

	return metadata, id.String(), nil
}

func verifyOverlay(ctx context.Context, overlay, backing string) error {
	out, err := exec.CommandContext( //nolint: gosec // operator-supplied state directory
		ctx, qemuImgBinary, "info", "--output=json", overlay,
	).Output()
	if err != nil {
		return fmt.Errorf("opening saved overlay %q: %w", overlay, err)
	}

	var info struct {
		Format        string `json:"format"`
		Backing       string `json:"backing-filename"`
		BackingFormat string `json:"backing-filename-format"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return fmt.Errorf("reading saved overlay info: %w", err)
	}
	if info.Format != "qcow2" || info.Backing != backing || info.BackingFormat != "qcow2" {
		return fmt.Errorf("%w: incompatible saved overlay %q (expected qcow2 backing %q)",
			boxenerrors.ErrBoxen, overlay, backing)
	}

	return nil
}

func writeInstanceMetadata(path string, metadata instanceMetadata) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), instanceMetadataFilename+".*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()

	writeErr := json.NewEncoder(tmp).Encode(metadata)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), path)
}
