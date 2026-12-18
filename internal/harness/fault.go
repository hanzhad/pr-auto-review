package harness

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/secret"
)

// Fault records a latched authentication or model fault for a harness tuple.
type Fault struct {
	Harness   string    `json:"harness"`
	Model     string    `json:"model"`
	CredKey   string    `json:"cred_key"`
	Reason    string    `json:"reason"`
	LatchedAt time.Time `json:"latched_at"`
}

type credentialKeyer interface {
	CredentialKey(name string) string
}

// CredKey computes a persistent credential key for fault matching without exposing secrets.
func CredKey(secretName string, store secret.Store) string {
	if secretName == "" || store == nil {
		return ""
	}
	if ck, ok := store.(credentialKeyer); ok {
		return ck.CredentialKey(secretName)
	}
	return fmt.Sprintf("gen:%d", store.Generation(secretName))
}

// LatchFault atomically writes a scrubbed fault record to <runtimeDir>/faults/<harness>.json.
func LatchFault(runtimeDir, harnessName, modelName, credKey, reason string, scrubber *secret.Scrubber) error {
	faultsDir, faultPath, err := faultPaths(runtimeDir, harnessName)
	if err != nil {
		return err
	}
	if err := secret.EnsureRuntimeDir(runtimeDir); err != nil {
		return err
	}
	if err := secret.EnsureRuntimeDir(faultsDir); err != nil {
		return err
	}
	if info, err := os.Lstat(faultPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("fault file must be a regular non-symlink file")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	sc := cmp.Or(scrubber, secret.NewScrubber())
	rec := Fault{
		Harness:   harnessName,
		Model:     modelName,
		CredKey:   credKey,
		Reason:    sc.Scrub(reason),
		LatchedAt: time.Now().UTC(),
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return writeFaultAtomic(faultsDir, faultPath, data)
}

// ReadFault reads <runtimeDir>/faults/<harness>.json while refusing symlinks.
func ReadFault(runtimeDir, harnessName string) (Fault, bool, error) {
	faultsDir, faultPath, err := faultPaths(runtimeDir, harnessName)
	if err != nil {
		return Fault{}, false, err
	}
	exists, err := checkExistingDir(runtimeDir)
	if err != nil || !exists {
		return Fault{}, false, err
	}
	exists, err = checkExistingDir(faultsDir)
	if err != nil || !exists {
		return Fault{}, false, err
	}
	exists, err = checkExistingRegularFile(faultPath)
	if err != nil || !exists {
		return Fault{}, false, err
	}
	data, err := os.ReadFile(faultPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Fault{}, false, nil
		}
		return Fault{}, false, err
	}
	var f Fault
	if err := json.Unmarshal(data, &f); err != nil {
		return Fault{}, false, fmt.Errorf("decode fault %s: %w", harnessName, err)
	}
	return f, true, nil
}

// ActiveFault returns the latched fault when (harness, model, credKey) matches.
func ActiveFault(runtimeDir, harnessName, modelName, credKey string) (Fault, bool, error) {
	f, ok, err := ReadFault(runtimeDir, harnessName)
	if err != nil || !ok {
		return Fault{}, false, err
	}
	if f.Harness == harnessName && f.Model == modelName && f.CredKey == credKey {
		return f, true, nil
	}
	return Fault{}, false, nil
}

// ClearFault removes <runtimeDir>/faults/<harness>.json while refusing symlinks.
func ClearFault(runtimeDir, harnessName string) error {
	faultsDir, faultPath, err := faultPaths(runtimeDir, harnessName)
	if err != nil {
		return err
	}
	exists, err := checkExistingDir(runtimeDir)
	if err != nil || !exists {
		return err
	}
	exists, err = checkExistingDir(faultsDir)
	if err != nil || !exists {
		return err
	}
	exists, err = checkExistingRegularFile(faultPath)
	if err != nil || !exists {
		return err
	}
	if err := os.Remove(faultPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func faultPaths(runtimeDir, harnessName string) (string, string, error) {
	if strings.TrimSpace(runtimeDir) == "" {
		return "", "", errors.New("runtime_dir is empty")
	}
	if err := secret.ValidateName(harnessName); err != nil {
		return "", "", fmt.Errorf("invalid harness name: %w", err)
	}
	faultsDir := filepath.Join(runtimeDir, "faults")
	return faultsDir, filepath.Join(faultsDir, harnessName+".json"), nil
}

func checkExistingDir(dir string) (bool, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return false, fmt.Errorf("%q must be a non-symlink directory", dir)
	}
	return true, nil
}

func checkExistingRegularFile(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, fmt.Errorf("%q must be a regular non-symlink file", path)
	}
	return true, nil
}

func writeFaultAtomic(dir, target string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".fault-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	_, werr := tmp.Write(data)
	if err = cmp.Or(werr, tmp.Chmod(0o600), tmp.Sync(), tmp.Close()); err != nil {
		_ = tmp.Close()
		return err
	}
	return os.Rename(tmpName, target)
}
