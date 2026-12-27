package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/gitops"
	"github.com/hanzhad/pr-auto-review/internal/harness"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/review"
	"github.com/hanzhad/pr-auto-review/internal/sandbox"
	"github.com/hanzhad/pr-auto-review/internal/scheduler"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

type Event struct {
	Event string `json:"event"`
	At    string `json:"at"`
	Error string `json:"error,omitempty"`
}

type Options struct {
	ConfigPath, RuntimeDir, MaterialRoot, CloneRoot string
	ConfigExplicit, VPSMode                         bool
	Interval                                        time.Duration
	Store                                           secret.Store
	AvailMemoryMB                                   func() (int, bool)
	ForgeFactory                                    func(context.Context, model.Config, model.RepoConfig, secret.Store) (forge.Forge, error)
	ReviewFunc                                      func(context.Context, review.RunRequest) (review.RunResult, error)
	EventWriter                                     io.Writer
	OnEvent                                         func(Event)
}

type Daemon struct {
	opts                Options
	tmpfs               atomic.Pointer[secret.TmpfsStore]
	tickMu, cfgMu, evMu sync.Mutex
	cfg                 model.Config
	cfgJSON             string
	secretGen           atomic.Uint64
	lastSchedGen        uint64
	sched               *scheduler.Scheduler
	globalErr           *model.TickError
	log                 *RotatingLog
	conns               sync.Map
	rpcWG               sync.WaitGroup
}

type mirrorStore struct {
	primary secret.Store
	tmpfs   *atomic.Pointer[secret.TmpfsStore]
}

func (m *mirrorStore) Set(ctx context.Context, name string, value []byte) error {
	err := m.primary.Set(ctx, name, value)
	if ts := m.tmpfs.Load(); err == nil && ts != nil {
		return ts.Set(ctx, name, value)
	}
	return err
}
func (m *mirrorStore) Import(ctx context.Context, items map[string][]byte) error {
	err := m.primary.Import(ctx, items)
	if ts := m.tmpfs.Load(); err == nil && ts != nil {
		return ts.Import(ctx, items)
	}
	return err
}
func (m *mirrorStore) Status(ctx context.Context, names []string) ([]secret.Status, error) {
	return m.primary.Status(ctx, names)
}
func (m *mirrorStore) Scrubber() *secret.Scrubber { return m.primary.Scrubber() }
func (m *mirrorStore) Resolve(ctx context.Context, name string) ([]byte, bool) {
	return m.primary.Resolve(ctx, name)
}
func (m *mirrorStore) Generation(name string) uint64 { return m.primary.Generation(name) }
func (m *mirrorStore) CredentialKey(name string) string {
	if ck, ok := m.primary.(interface{ CredentialKey(string) string }); ok {
		return ck.CredentialKey(name)
	}
	return fmt.Sprintf("gen:%d", m.primary.Generation(name))
}
func (d *Daemon) schedStore() secret.Store {
	return &mirrorStore{primary: d.opts.Store, tmpfs: &d.tmpfs}
}

func New(opts Options) (*Daemon, error) {
	var err error
	if opts.ConfigPath == "" {
		opts.ConfigPath, opts.ConfigExplicit, err = config.ResolvePath("")
	}
	cfg, cErr := config.LoadOrDefault(opts.ConfigPath, opts.ConfigExplicit)
	if err = cmp.Or(err, cErr); err != nil {
		return nil, err
	}
	opts.RuntimeDir = cmp.Or(opts.RuntimeDir, cfg.Secrets.RuntimeDir, config.DefaultRuntimeDir())
	opts.MaterialRoot = cmp.Or(opts.MaterialRoot, sandbox.DefaultMaterialRoot())
	opts.CloneRoot = cmp.Or(opts.CloneRoot, gitops.DefaultCloneRoot())
	if cfg.Secrets.RuntimeDir = opts.RuntimeDir; opts.Store == nil {
		opts.Store = secret.NewMemoryStore()
		if opts.VPSMode || cfg.Secrets.Mode == "vps" {
			opts.Store = secret.NewVPSStore(cfg.Secrets.VPS, io.Discard)
		}
	}
	b, _ := json.Marshal(cfg)
	d := &Daemon{opts: opts, cfg: cfg, cfgJSON: string(b)}
	d.resetSched()
	return d, nil
}

func (d *Daemon) resetSched() {
	d.sched, d.lastSchedGen = scheduler.New(scheduler.Options{Store: d.schedStore(), AvailMemoryMB: d.opts.AvailMemoryMB, ForgeFactory: d.opts.ForgeFactory, ReviewFunc: d.opts.ReviewFunc}), d.secretGen.Load()
}

func (d *Daemon) Run(ctx context.Context) error {
	ctx = cmp.Or(ctx, context.Background())
	lock, err := scheduler.AcquireDaemonLock(d.opts.RuntimeDir)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	sock := filepath.Join(d.opts.RuntimeDir, "control.sock")
	if info, e := os.Lstat(sock); e == nil {
		if info.Mode()&os.ModeSocket == 0 && !info.Mode().IsRegular() {
			return errors.New("stale control.sock invalid")
		}
		if err = os.Remove(sock); err != nil {
			return err
		}
	}
	defer func() { _ = os.Remove(sock) }()
	lg, err := NewRotatingLog(d.opts.RuntimeDir, DefaultMaxLogBytes)
	if err != nil {
		return err
	}
	d.evMu.Lock()
	d.log = lg
	d.evMu.Unlock()
	defer func() {
		d.evMu.Lock()
		_ = d.log.Close()
		d.log = nil
		d.evMu.Unlock()
	}()
	if err = d.initTmpfs(ctx); err != nil {
		return err
	}
	d.pruneOrphans(ctx)
	_ = writeStatusAtomic(d.opts.RuntimeDir, model.StatusSnapshot{Phase: "idle", Active: []model.ActiveReview{}, Queued: []model.QueuedPR{}, IntervalS: max(1, int(d.interval()/time.Second)), StartedAt: nowUTC()})
	ln, err := net.Listen("unix", sock)
	if err = cmp.Or(err, os.Chmod(sock, 0o600)); err != nil {
		if ln != nil {
			_ = ln.Close()
		}
		return err
	}
	defer func() { _ = ln.Close() }()
	acceptDone := make(chan struct{})
	go func() {
		defer close(acceptDone)
		for c, e := ln.Accept(); e == nil; c, e = ln.Accept() {
			d.conns.Store(c, struct{}{})
			d.rpcWG.Add(1)
			go d.serveConn(ctx, c, &d.rpcWG)
		}
	}()
	d.emit("daemon.ready", "")
	for timer := time.NewTimer(0); ; timer.Reset(d.interval()) {
		select {
		case <-ctx.Done():
			timer.Stop()
			_ = ln.Close()
			<-acceptDone
			d.conns.Range(func(k, _ any) bool { _ = k.(net.Conn).Close(); return true })
			d.rpcWG.Wait()
			d.tickMu.Lock()
			d.tickMu.Unlock()
			d.emit("daemon.stop", "")
			return nil
		case <-timer.C:
			_, _ = d.RunTick(ctx)
		}
	}
}

func (d *Daemon) RunTick(ctx context.Context) (model.StatusSnapshot, error) {
	d.tickMu.Lock()
	defer d.tickMu.Unlock()
	return d.runTickLocked(ctx)
}

func (d *Daemon) SetSecret(ctx context.Context, name string, value []byte) error {
	return d.ImportSecrets(ctx, map[string][]byte{name: value})
}

func (d *Daemon) ImportSecrets(ctx context.Context, items map[string][]byte) error {
	for _, v := range items {
		harness.ScrubberOf(d.opts.Store).Add(v)
	}
	if err := d.opts.Store.Import(ctx, items); err != nil {
		return err
	}
	if ts := d.tmpfs.Load(); ts != nil {
		if err := ts.Import(ctx, items); err != nil {
			return err
		}
	}
	d.secretGen.Add(1)
	return nil
}

func (d *Daemon) runTickLocked(ctx context.Context) (model.StatusSnapshot, error) {
	d.emit("tick.start", "")
	sc, reset := harness.ScrubberOf(d.opts.Store), d.secretGen.Load() != d.lastSchedGen
	if newCfg, err := config.LoadOrDefault(d.opts.ConfigPath, d.opts.ConfigExplicit); err != nil {
		reason := sc.Scrub(err.Error())
		d.globalErr = &model.TickError{ErrorKind: "config_reload", Reason: reason, At: nowUTC()}
		d.emit("config.reload_error", reason)
	} else {
		newCfg.Secrets.RuntimeDir, d.globalErr = d.opts.RuntimeDir, nil
		b, _ := json.Marshal(newCfg)
		d.cfgMu.Lock()
		if d.cfg = newCfg; string(b) != d.cfgJSON {
			d.cfgJSON, reset = string(b), true
			_ = harness.ClearModelFaults(d.opts.RuntimeDir)
		}
		d.cfgMu.Unlock()
	}
	if d.sched == nil {
		d.resetSched()
	} else if reset {
		d.lastSchedGen = d.secretGen.Load()
		d.sched.InvalidateETags()
	}
	snap, err := d.sched.Tick(ctx, d.currentConfig())
	if d.globalErr != nil {
		if snap.TickErrors == nil {
			snap.TickErrors = map[string]model.TickError{}
		}
		snap.TickErrors["_global"] = *d.globalErr
		_ = writeStatusAtomic(d.opts.RuntimeDir, snap)
	}
	d.emit("tick.done", scrubErr(sc, err))
	return snap, err
}

func (d *Daemon) emit(name, errMsg string) {
	ev := Event{Event: name, At: nowUTC(), Error: harness.ScrubberOf(d.opts.Store).Scrub(errMsg)}
	line, _ := json.Marshal(ev)
	line = append(line, '\n')
	d.evMu.Lock()
	if d.log != nil {
		_, _ = d.log.Write(line)
	}
	if d.opts.EventWriter != nil {
		_, _ = d.opts.EventWriter.Write(line)
	}
	d.evMu.Unlock()
	if d.opts.OnEvent != nil {
		d.opts.OnEvent(ev)
	}
}

func (d *Daemon) currentConfig() model.Config { d.cfgMu.Lock(); defer d.cfgMu.Unlock(); return d.cfg }
func (d *Daemon) interval() time.Duration {
	if d.opts.Interval > 0 {
		return d.opts.Interval
	}
	iv, _ := time.ParseDuration(d.currentConfig().Interval)
	return cmp.Or(iv, 180*time.Second)
}

func (d *Daemon) pruneOrphans(ctx context.Context) {
	for _, pat := range []string{filepath.Join(d.opts.RuntimeDir, "material", "*"), filepath.Join(d.opts.RuntimeDir, "worktree", "*"), filepath.Join(d.opts.MaterialRoot, "auto-review-material.*"), filepath.Join(d.opts.CloneRoot, ".worktrees", "auto-review-wt-*")} {
		if info, err := os.Lstat(filepath.Dir(pat)); err == nil && info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			ms, _ := filepath.Glob(pat)
			for _, m := range ms {
				_ = os.RemoveAll(m)
			}
		}
	}
	repos, _ := filepath.Glob(filepath.Join(d.opts.CloneRoot, "*", "*"))
	for _, r := range repos {
		if filepath.Base(filepath.Dir(r)) == ".worktrees" {
			continue
		}
		if info, err := os.Lstat(r); err == nil && info.IsDir() {
			_ = gitops.WorktreePrune(ctx, r)
		}
	}
}

func (d *Daemon) initTmpfs(ctx context.Context) error {
	if _, ok := d.opts.Store.(*secret.TmpfsStore); ok || !secret.IsTmpfs(d.opts.RuntimeDir) {
		return nil
	}
	ts, err := secret.NewTmpfsStore(d.opts.RuntimeDir)
	if err != nil {
		return err
	}
	d.tmpfs.Store(ts)
	secDir := filepath.Join(d.opts.RuntimeDir, "secrets")
	if info, err := os.Lstat(secDir); err == nil && (info.Mode()&os.ModeSymlink != 0 || !info.IsDir()) {
		return errors.New("invalid secrets dir")
	}
	ents, err := os.ReadDir(secDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	items := map[string][]byte{}
	for _, e := range ents {
		if v, ok := ts.Resolve(ctx, e.Name()); secret.ValidateName(e.Name()) == nil && ok {
			items[e.Name()] = v
		}
	}
	if err != nil || len(items) == 0 {
		return err
	}
	return d.opts.Store.Import(ctx, items)
}

func nowUTC() string { return time.Now().UTC().Format(time.RFC3339) }

func scrubErr(sc interface{ Scrub(string) string }, err error) string {
	if err == nil {
		return ""
	}
	return sc.Scrub(err.Error())
}

func writeStatusAtomic(rtDir string, snap model.StatusSnapshot) error {
	b, err := json.Marshal(snap)
	if err = cmp.Or(err, checkReg(filepath.Join(rtDir, "status.json"))); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(rtDir, ".status.json.*.tmp")
	if err != nil {
		return err
	}
	if _, wErr := tmp.Write(append(b, '\n')); cmp.Or(wErr, tmp.Chmod(0o600), tmp.Close()) != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return cmp.Or(wErr, errors.New("status write failed"))
	}
	return os.Rename(tmp.Name(), filepath.Join(rtDir, "status.json"))
}
