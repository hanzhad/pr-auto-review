package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/config"
	"github.com/hanzhad/pr-auto-review/internal/daemon"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func loadConfigForCLI(cfgPath string, explicit bool) (model.Config, error) {
	cfg, err := config.LoadOrDefault(cfgPath, explicit)
	if err != nil {
		if pe, ok := err.(*os.PathError); ok {
			err = fmt.Errorf("config %s failed: %w", pe.Op, pe.Err)
		}
		return cfg, err
	}
	return cfg, nil
}

func openStoreForCLI(cfgPath string, explicit, vpsFlag, allowMem bool, stderr io.Writer) (model.Config, string, secret.Store, error) {
	cfg, err := loadConfigForCLI(cfgPath, explicit)
	if err != nil {
		return cfg, "", nil, err
	}
	mode := cfg.Secrets.Mode
	if vpsFlag {
		mode = "vps"
	}
	if mode == "vps" {
		return cfg, mode, secret.NewVPSStore(cfg.Secrets.VPS, stderr), secret.EnsureRuntimeDir(cfg.Secrets.RuntimeDir)
	}
	if allowMem {
		if err = secret.EnsureRuntimeDir(cfg.Secrets.RuntimeDir); err != nil || !secret.IsTmpfs(cfg.Secrets.RuntimeDir) {
			return cfg, mode, secret.NewMemoryStore(), err
		}
	}
	st, err := secret.NewTmpfsStore(cfg.Secrets.RuntimeDir)
	return cfg, mode, st, err
}

func emitCLIResult(args []string, stdout, stderr io.Writer, payload map[string]any, text string, sc *secret.Scrubber, err error) int {
	wantJSON := HasJSONFlag(args)
	if err != nil {
		return Fail(wantJSON, stdout, stderr, cmp.Or(sc, secret.NewScrubber()).Scrub(err.Error()))
	}
	if payload != nil && wantJSON {
		WriteJSON(stdout, payload)
	} else {
		_, _ = io.WriteString(stdout, text)
	}
	return 0
}

func RunSecret(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	payload, text, sc, err := runSecretSub(args, stdin, stderr)
	return emitCLIResult(args, stdout, stderr, payload, text, sc, err)
}

func runSecretSub(args []string, stdin io.Reader, stderr io.Writer) (map[string]any, string, *secret.Scrubber, error) {
	if len(args) == 0 || (strings.HasPrefix(args[0], "-") && args[0] != "--help" && args[0] != "-h") {
		return nil, "", nil, errors.New("missing secret subcommand")
	}
	sub := args[0]
	if sub == "--help" || sub == "-h" || sub == "help" {
		return nil, "Usage: auto-review secret <set|import> [flags]\n", nil, nil
	}
	valFlags, boolFlags, wantPos := []string{"--config"}, []string{"--json", "--vps-secrets"}, 1
	if sub == "import" {
		valFlags, wantPos = append(valFlags, "--format"), 0
	} else if sub != "set" {
		return nil, "", nil, fmt.Errorf("unknown secret subcommand: %s", sub)
	}
	vals, bools, pos, cfgPath, explicit, err := parseRepoCmd(args[1:], valFlags, boolFlags, wantPos)
	if err != nil {
		return nil, "", nil, err
	}
	cfg, err := loadConfigForCLI(cfgPath, explicit)
	if err != nil {
		return nil, "", nil, err
	}
	mode := cfg.Secrets.Mode
	if bools["--vps-secrets"] {
		mode = "vps"
	}
	if mode != "vps" && daemon.IsRunning(cfg.Secrets.RuntimeDir) {
		sc := secret.NewScrubber()
		raw, err := secret.ReadLimited(stdin)
		if err != nil {
			return nil, "", sc, err
		}
		sc.Add(raw)
		if sub == "set" {
			norm, nErr := secret.NormalizeValue(raw)
			if nErr == nil {
				nErr = secret.ValidateName(pos[0])
			}
			if nErr != nil {
				return nil, "", sc, nErr
			}
			sc.Add(norm)
			err = callDaemon(cfg.Secrets.RuntimeDir, 30*time.Second, "secret.set", map[string]any{"name": pos[0], "value": string(norm)}, nil)
			return map[string]any{"ok": true, "mode": mode, "name": pos[0]}, fmt.Sprintf("set secret %s (%s)\n", pos[0], mode), sc, err
		}
		items, pErr := secret.ParseImport(cmp.Or(vals["--format"], "auto"), raw)
		if pErr != nil {
			return nil, "", sc, pErr
		}
		strItems, names := make(map[string]string, len(items)), make([]string, 0, len(items))
		for k, v := range items {
			sc.Add(v)
			strItems[k], names = string(v), append(names, k)
		}
		slices.Sort(names)
		err = callDaemon(cfg.Secrets.RuntimeDir, 30*time.Second, "secret.import", map[string]any{"items": strItems}, nil)
		return map[string]any{"ok": true, "mode": mode, "imported": names}, fmt.Sprintf("imported %d secret(s) (%s)\n", len(names), mode), sc, err
	}
	_, mode, store, err := openStoreForCLI(cfgPath, explicit, bools["--vps-secrets"], false, stderr)
	if err != nil {
		return nil, "", nil, err
	}
	sc := store.Scrubber()
	raw, err := secret.ReadLimited(stdin)
	if err != nil {
		return nil, "", sc, err
	}
	sc.Add(raw)
	if sub == "set" {
		return map[string]any{"ok": true, "mode": mode, "name": pos[0]}, fmt.Sprintf("set secret %s (%s)\n", pos[0], mode), sc, store.Set(context.Background(), pos[0], raw)
	}
	items, err := secret.ParseImport(cmp.Or(vals["--format"], "auto"), raw)
	if err == nil {
		err = store.Import(context.Background(), items)
	}
	names := make([]string, 0, len(items))
	for k := range items {
		names = append(names, k)
	}
	slices.Sort(names)
	return map[string]any{"ok": true, "mode": mode, "imported": names}, fmt.Sprintf("imported %d secret(s) (%s)\n", len(names), mode), sc, err
}
