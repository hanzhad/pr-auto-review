package harness

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/secret"
)

const (
	FaultKindAuth         = "auth"
	FaultKindModelInvalid = "model_invalid"
)

// Fault records a latched authentication or model fault for a harness tuple.
type Fault struct {
	Kind      string    `json:"kind,omitempty"`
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
		Kind:      FaultKindAuth,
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

func modelFaultPaths(runtimeDir, harnessName, modelName string) (string, string, error) {
	if strings.TrimSpace(runtimeDir) == "" {
		return "", "", errors.New("runtime_dir is empty")
	}
	if err := secret.ValidateName(harnessName); err != nil {
		return "", "", fmt.Errorf("invalid harness name: %w", err)
	}
	sum := sha256.Sum256([]byte(modelName))
	tag := hex.EncodeToString(sum[:])[:16]
	faultsDir := filepath.Join(runtimeDir, "faults")
	return faultsDir, filepath.Join(faultsDir, fmt.Sprintf("model-%s-%s.json", harnessName, tag)), nil
}

// LatchModelFault atomically writes a scrubbed model fault record to <runtimeDir>/faults/model-<harness>-<sha256[:16]>.json.
func LatchModelFault(runtimeDir, harnessName, modelName, reason string, scrubber *secret.Scrubber) error {
	faultsDir, faultPath, err := modelFaultPaths(runtimeDir, harnessName, modelName)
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
		Kind:      FaultKindModelInvalid,
		Harness:   harnessName,
		Model:     modelName,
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

// ActiveModelFault returns the latched model fault when (harness, model) matches.
func ActiveModelFault(runtimeDir, harnessName, modelName string) (Fault, bool, error) {
	faultsDir, faultPath, err := modelFaultPaths(runtimeDir, harnessName, modelName)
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
		return Fault{}, false, fmt.Errorf("decode model fault %s/%s: %w", harnessName, modelName, err)
	}
	if f.Harness == harnessName && f.Model == modelName {
		return f, true, nil
	}
	return Fault{}, false, nil
}

// ClearModelFaults removes all model-*.json fault files while leaving auth fault files intact.
func ClearModelFaults(runtimeDir string) error {
	if strings.TrimSpace(runtimeDir) == "" {
		return errors.New("runtime_dir is empty")
	}
	exists, err := checkExistingDir(runtimeDir)
	if err != nil || !exists {
		return err
	}
	faultsDir := filepath.Join(runtimeDir, "faults")
	exists, err = checkExistingDir(faultsDir)
	if err != nil || !exists {
		return err
	}
	entries, err := os.ReadDir(faultsDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "model-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		p := filepath.Join(faultsDir, name)
		exists, err := checkExistingRegularFile(p)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
