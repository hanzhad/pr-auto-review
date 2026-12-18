package secret

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/hanzhad/pr-auto-review/internal/model"
)

const maxSecretBytes = 1 << 20

type Readiness string

const (
	ReadyPresent Readiness = "present"
	ReadyMissing Readiness = "missing"
	ReadyInvalid Readiness = "invalid"
)

type Status struct {
	Name      string    `json:"name"`
	Source    string    `json:"source"`
	Readiness Readiness `json:"readiness"`
}

type Store interface {
	Set(ctx context.Context, name string, value []byte) error
	Import(ctx context.Context, items map[string][]byte) error
	Status(ctx context.Context, names []string) ([]Status, error)
	Scrubber() *Scrubber
	Resolve(ctx context.Context, name string) ([]byte, bool)
	Generation(name string) uint64
}

var (
	nameRE      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	pemRE       = regexp.MustCompile("-----(?:BEGIN|END) " + `(?:[A-Z0-9]+ )*` + "PRIVATE KEY-----")
	tokenRE     = regexp.MustCompile("lin_" + `api_[A-Za-z0-9_-]+|` + "lin_" + `oauth_[A-Za-z0-9._-]+|` + "ya29" + `\.[A-Za-z0-9._-]+|` + "gh" + `[pousr]_[A-Za-z0-9_]+|` + "github_" + `pat_[A-Za-z0-9_]+|` + "sk-" + `ant-[A-Za-z0-9_-]+`)
	urlUserRE   = regexp.MustCompile(`://[^/@\s]+@`)
	bearerTokRE = regexp.MustCompile(`(?i)Bearer\s+[A-Za-z0-9._~+/-]+=*`)
)

type Scrubber struct {
	mu       sync.RWMutex
	seen     map[string]struct{}
	literals []string
}

func NewScrubber() *Scrubber { return &Scrubber{seen: map[string]struct{}{}} }
func (s *Scrubber) Add(value []byte) {
	if s == nil || len(value) == 0 {
		return
	}
	raw := string(value)
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range append([]string{raw}, strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")...) {
		if _, ok := s.seen[c]; !ok && ((i == 0 && len(c) >= 8) || (i > 0 && len(c) >= 16)) {
			s.seen[c], s.literals = struct{}{}, append(s.literals, c)
		}
	}
	slices.SortFunc(s.literals, func(a, b string) int { return cmp.Or(len(b)-len(a), strings.Compare(a, b)) })
}
func (s *Scrubber) Scrub(text string) string {
	if text != "" && s != nil {
		s.mu.RLock()
		for _, lit := range s.literals {
			text = strings.ReplaceAll(text, lit, "[REDACTED]")
		}
		s.mu.RUnlock()
	}
	text = pemRE.ReplaceAllString(tokenRE.ReplaceAllString(text, "[REDACTED]"), "[REDACTED]")
	return bearerTokRE.ReplaceAllString(urlUserRE.ReplaceAllString(text, "://[REDACTED]@"), "Bearer [REDACTED]")
}

func ValidateName(name string) error {
	if !nameRE.MatchString(name) || strings.Contains(name, "..") {
		return fmt.Errorf("invalid secret name %q", name)
	}
	return nil
}
func ReadLimited(r io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxSecretBytes+1))
	if err == nil && len(data) > maxSecretBytes {
		err = errors.New("secret input exceeds 1 MiB limit")
	}
	return data, err
}
func NormalizeValue(raw []byte) ([]byte, error) {
	s := strings.TrimRight(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r\n")
	if len(s) == 0 {
		return nil, errors.New("secret value is empty")
	}
	return []byte(s), nil
}
func ParseImport(format string, raw []byte) (map[string][]byte, error) {
	if format == "auto" {
		format = "env"
		if t := bytes.TrimSpace(raw); len(t) > 0 && (t[0] == '{' || t[0] == '[') {
			format = "json"
		}
	}
	out := map[string][]byte{}
	add := func(k, v string) error {
		if err := ValidateName(k); err != nil || strings.TrimRight(v, "\r\n") == "" {
			return fmt.Errorf("invalid secret entry %q", k)
		}
		out[k] = []byte(v)
		return nil
	}
	if format == "json" {
		var obj map[string]string
		if err := json.Unmarshal(raw, &obj); err != nil || len(obj) == 0 {
			return nil, errors.New("invalid JSON secret import object")
		}
		for k, v := range obj {
			if err := add(k, strings.ReplaceAll(v, "\r\n", "\n")); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	if format != "env" {
		return nil, fmt.Errorf("unsupported import format %q", format)
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimLeft(strings.TrimPrefix(strings.TrimPrefix(line, "export "), "export\t"), " \t")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return nil, errors.New("invalid env import line: missing '='")
		}
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if err := add(strings.TrimSpace(k), v); err != nil {
			return nil, err
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no secrets found in env import")
	}
	return out, nil
}
func EnsureRuntimeDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return errors.New("runtime_dir is empty")
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err = os.MkdirAll(dir, 0o700); err == nil {
			info, err = os.Lstat(dir)
		}
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return errors.New("runtime_dir must be a non-symlink directory")
	}
	if info.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}
func prepItems(ctx context.Context, items map[string][]byte) (map[string][]byte, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(items) == 0 {
		return nil, errors.New("empty secret import")
	}
	clean := make(map[string][]byte, len(items))
	for k, v := range items {
		if err := ValidateName(k); err != nil {
			return nil, err
		}
		norm, err := NormalizeValue(v)
		if err != nil {
			return nil, fmt.Errorf("secret %q: %w", k, err)
		}
		clean[k] = norm
	}
	return clean, nil
}
func buildStatus(ctx context.Context, names []string, fn func(string) Status) ([]Status, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	out := make([]Status, 0, len(names))
	for _, n := range names {
		out = append(out, fn(n))
	}
	return out, nil
}

type MemoryStore struct {
	mu       sync.RWMutex
	data     map[string][]byte
	gen      map[string]uint64
	scrubber *Scrubber
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{data: map[string][]byte{}, gen: map[string]uint64{}, scrubber: NewScrubber()}
}
func (s *MemoryStore) Scrubber() *Scrubber { return s.scrubber }
func (s *MemoryStore) Set(ctx context.Context, n string, v []byte) error {
	return s.Import(ctx, map[string][]byte{n: v})
}
func (s *MemoryStore) Import(ctx context.Context, items map[string][]byte) error {
	clean, err := prepItems(ctx, items)
	if err != nil {
		return err
	}
	s.mu.Lock()
	for k, v := range clean {
		s.data[k] = v
		s.gen[k]++
		s.scrubber.Add(v)
	}
	s.mu.Unlock()
	return nil
}
func (s *MemoryStore) Resolve(ctx context.Context, name string) ([]byte, bool) {
	if (ctx != nil && ctx.Err() != nil) || ValidateName(name) != nil {
		return nil, false
	}
	s.mu.RLock()
	v := s.data[name]
	s.mu.RUnlock()
	if len(v) == 0 {
		return nil, false
	}
	return slices.Clone(v), true
}
func (s *MemoryStore) Generation(name string) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.gen[name]
}
func (s *MemoryStore) CredentialKey(name string) string {
	if ValidateName(name) != nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.data[name]) == 0 {
		return ""
	}
	return fmt.Sprintf("mem:%d", s.gen[name])
}
func (s *MemoryStore) Status(ctx context.Context, names []string) ([]Status, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return buildStatus(ctx, names, func(name string) Status {
		r := ReadyMissing
		if ValidateName(name) != nil {
			r = ReadyInvalid
		} else if len(s.data[name]) > 0 {
			r = ReadyPresent
		}
		return Status{Name: name, Source: "memory", Readiness: r}
	})
}

type TmpfsStore struct {
	mu                     sync.RWMutex
	runtimeDir, secretsDir string
	gen                    map[string]uint64
	scrubber               *Scrubber
}

func NewTmpfsStore(runtimeDir string) (*TmpfsStore, error) {
	if !IsTmpfs(runtimeDir) {
		return nil, errors.New("runtime_dir is not backed by tmpfs; refusing host disk write")
	}
	if err := EnsureRuntimeDir(runtimeDir); err != nil {
		return nil, err
	}
	return &TmpfsStore{runtimeDir: runtimeDir, secretsDir: filepath.Join(runtimeDir, "secrets"), gen: map[string]uint64{}, scrubber: NewScrubber()}, nil
}
func (s *TmpfsStore) Scrubber() *Scrubber { return s.scrubber }
func (s *TmpfsStore) Set(ctx context.Context, n string, v []byte) error {
	return s.Import(ctx, map[string][]byte{n: v})
}
func (s *TmpfsStore) Import(ctx context.Context, items map[string][]byte) error {
	clean, err := prepItems(ctx, items)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !IsTmpfs(s.runtimeDir) {
		return errors.New("runtime_dir is not backed by tmpfs")
	}
	for _, dir := range []string{s.runtimeDir, s.secretsDir} {
		if err := EnsureRuntimeDir(dir); err != nil {
			return err
		}
	}
	staged := make([][2]string, 0, len(clean))
	defer func() {
		for _, f := range staged {
			_ = os.Remove(f[0])
		}
	}()
	for k, v := range clean {
		target := filepath.Join(s.secretsDir, k)
		if info, err := os.Lstat(target); (err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular())) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
			return errors.New("invalid secret target")
		}
		tmpName, err := stageTmpfsFile(s.secretsDir, v)
		if err != nil {
			return err
		}
		staged = append(staged, [2]string{tmpName, target})
	}
	for _, f := range staged {
		if err := os.Rename(f[0], f[1]); err != nil {
			return err
		}
		name := filepath.Base(f[1])
		s.gen[name]++
		s.scrubber.Add(clean[name])
	}
	return nil
}
func stageTmpfsFile(dir string, val []byte) (string, error) {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	if err = tmp.Chmod(0o600); err == nil {
		if _, err = tmp.Write(val); err == nil {
			if err = tmp.Sync(); err == nil {
				if err = tmp.Close(); err == nil {
					return tmp.Name(), nil
				}
			}
		}
	}
	_ = tmp.Close()
	_ = os.Remove(tmp.Name())
	return "", err
}
func (s *TmpfsStore) Resolve(ctx context.Context, name string) ([]byte, bool) {
	if (ctx != nil && ctx.Err() != nil) || ValidateName(name) != nil {
		return nil, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !IsTmpfs(s.runtimeDir) || !isSafeDir(s.runtimeDir) || !isSafeDir(s.secretsDir) {
		return nil, false
	}
	target := filepath.Join(s.secretsDir, name)
	info, err := os.Lstat(target)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() <= 0 || info.Size() > maxSecretBytes {
		return nil, false
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return nil, false
	}
	return normalizeAndScrub(s.scrubber, data)
}
func (s *TmpfsStore) Generation(name string) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.gen[name]
}
func (s *TmpfsStore) CredentialKey(name string) string {
	if ValidateName(name) != nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if !IsTmpfs(s.runtimeDir) || !isSafeDir(s.runtimeDir) || !isSafeDir(s.secretsDir) {
		return ""
	}
	target := filepath.Join(s.secretsDir, name)
	info, err := os.Lstat(target)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() <= 0 || info.Size() > maxSecretBytes {
		return ""
	}
	key, _ := fileIdentityKey("tmpfs", target, info)
	return key
}
func isSafeDir(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() && info.Mode().Perm() == 0o700
}
func normalizeAndScrub(sc *Scrubber, raw []byte) ([]byte, bool) {
	norm, err := NormalizeValue(raw)
	if err != nil {
		return nil, false
	}
	sc.Add(norm)
	return norm, true
}
func (s *TmpfsStore) Status(ctx context.Context, names []string) ([]Status, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return buildStatus(ctx, names, func(name string) Status {
		r := ReadyInvalid
		if ValidateName(name) == nil {
			if info, err := os.Lstat(filepath.Join(s.secretsDir, name)); errors.Is(err, os.ErrNotExist) {
				r = ReadyMissing
			} else if err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() && info.Mode().Perm() == 0o600 && info.Size() > 0 {
				r = ReadyPresent
			}
		}
		return Status{Name: name, Source: "tmpfs", Readiness: r}
	})
}

type VPSStore struct {
	cfg model.VPSConfig
	mem *MemoryStore
	w   io.Writer
}

func NewVPSStore(cfg model.VPSConfig, warn io.Writer) *VPSStore {
	mem := NewMemoryStore()
	for _, k := range cfg.Env {
		if v, ok := os.LookupEnv(k); ok && v != "" {
			mem.scrubber.Add([]byte(v))
		}
	}
	for _, p := range cfg.Files {
		if data, ok := readSafeVPSFile(p); ok {
			mem.scrubber.Add(data)
		}
	}
	return &VPSStore{cfg: cfg, mem: mem, w: cmp.Or(warn, io.Discard)}
}
func (s *VPSStore) Scrubber() *Scrubber { return s.mem.Scrubber() }
func (s *VPSStore) Set(ctx context.Context, n string, v []byte) error {
	return s.logWrite(s.mem.Set(ctx, n, v), "warning: vps overlay updated for %q only; host env and files unchanged\n", n)
}
func (s *VPSStore) Import(ctx context.Context, items map[string][]byte) error {
	return s.logWrite(s.mem.Import(ctx, items), "warning: vps overlay imported %d secret(s) only; host env and files unchanged\n", len(items))
}
func (s *VPSStore) Resolve(ctx context.Context, name string) ([]byte, bool) {
	if (ctx != nil && ctx.Err() != nil) || ValidateName(name) != nil {
		return nil, false
	}
	if v, ok := s.mem.Resolve(ctx, name); ok {
		return v, true
	}
	if envKey, ok := s.cfg.Env[name]; ok {
		if v, set := os.LookupEnv(envKey); set {
			return normalizeAndScrub(s.mem.scrubber, []byte(v))
		}
		return nil, false
	}
	if filePath, ok := s.cfg.Files[name]; ok {
		if data, ok := readSafeVPSFile(filePath); ok {
			return normalizeAndScrub(s.mem.scrubber, data)
		}
	}
	return nil, false
}
func (s *VPSStore) Generation(name string) uint64 { return s.mem.Generation(name) }
func (s *VPSStore) CredentialKey(name string) string {
	if ValidateName(name) != nil {
		return ""
	}
	s.mem.mu.RLock()
	hasOverlay, gen := len(s.mem.data[name]) > 0, s.mem.gen[name]
	s.mem.mu.RUnlock()
	if hasOverlay {
		return fmt.Sprintf("overlay:%d", gen)
	}
	if envKey, ok := s.cfg.Env[name]; ok {
		if v, set := os.LookupEnv(envKey); set && strings.TrimRight(v, "\r\n") != "" {
			return "env:" + envKey
		}
		return ""
	}
	if filePath, ok := s.cfg.Files[name]; ok {
		if info, err := os.Lstat(filePath); err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= maxSecretBytes {
			if key, ok := fileIdentityKey("vps_file", filePath, info); ok {
				return key
			}
		}
	}
	return ""
}
func (s *VPSStore) logWrite(err error, msg string, arg any) error {
	if err == nil {
		_, _ = fmt.Fprintf(s.w, msg, arg)
	}
	return err
}
func (s *VPSStore) Status(ctx context.Context, names []string) ([]Status, error) {
	s.mem.mu.RLock()
	defer s.mem.mu.RUnlock()
	return buildStatus(ctx, names, func(name string) Status {
		src, r := "memory", ReadyMissing
		if envKey, ok := s.cfg.Env[name]; ok {
			src = "vps_env"
			if v, set := os.LookupEnv(envKey); set && strings.TrimRight(v, "\r\n") != "" {
				r = ReadyPresent
			}
		} else if filePath, ok := s.cfg.Files[name]; ok {
			src, r = "vps_file", ReadyInvalid
			if _, err := os.Lstat(filePath); errors.Is(err, os.ErrNotExist) {
				r = ReadyMissing
			} else if data, ok := readSafeVPSFile(filePath); ok && len(bytes.TrimRight(data, "\r\n")) > 0 {
				r = ReadyPresent
			}
		}
		if len(s.mem.data[name]) > 0 {
			r = ReadyPresent
		}
		return Status{Name: name, Source: src, Readiness: r}
	})
}

func readSafeVPSFile(path string) ([]byte, bool) {
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSymlink == 0 && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= maxSecretBytes {
		data, err := os.ReadFile(path)
		return data, err == nil && len(data) > 0
	}
	return nil, false
}
