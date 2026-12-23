package github_test

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/pr-auto-review/internal/forge"
	"github.com/hanzhad/pr-auto-review/internal/forge/forgetest"
	"github.com/hanzhad/pr-auto-review/internal/forge/github"
	"github.com/hanzhad/pr-auto-review/internal/model"
	"github.com/hanzhad/pr-auto-review/internal/secret"
)

func generateAppKeys(t *testing.T) (*rsa.PrivateKey, string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	pkcs1 := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA " + "PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})
	pkcs8Bytes, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("x509.MarshalPKCS8PrivateKey: %v", err)
	}
	pkcs8 := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE " + "KEY",
		Bytes: pkcs8Bytes,
	})
	return key, string(pkcs1), string(pkcs8)
}

func syntheticInstToken(seed string) string {
	return "inst-tok-" + strings.Repeat(seed, 3)
}

func verifyAppJWT(t *testing.T, authHeader string, pub *rsa.PublicKey, wantAppID int64, minNow, maxNow time.Time) string {
	t.Helper()
	if !strings.HasPrefix(authHeader, "Bearer ") {
		t.Fatalf("expected Bearer JWT header, got %q", authHeader)
	}
	tok := strings.TrimPrefix(authHeader, "Bearer ")
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("expected 3 JWT segments, got %d", len(parts))
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode JWT header: %v", err)
	}
	var hdr struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatalf("unmarshal JWT header: %v", err)
	}
	if hdr.Alg != "RS256" {
		t.Fatalf("JWT alg = %q, want RS256", hdr.Alg)
	}

	payBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode JWT payload: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(payBytes))
	dec.UseNumber()
	var claims map[string]any
	if err := dec.Decode(&claims); err != nil {
		t.Fatalf("unmarshal JWT payload: %v", err)
	}

	wantIss := strconv.FormatInt(wantAppID, 10)
	switch iss := claims["iss"].(type) {
	case json.Number:
		if iss.String() != wantIss {
			t.Fatalf("JWT iss = %s, want %s", iss.String(), wantIss)
		}
	case string:
		if iss != wantIss {
			t.Fatalf("JWT iss = %q, want %q", iss, wantIss)
		}
	default:
		t.Fatalf("JWT iss missing or unexpected type %T (%v)", claims["iss"], claims["iss"])
	}

	iatNum, ok := claims["iat"].(json.Number)
	if !ok {
		t.Fatalf("JWT iat missing or unexpected type %T", claims["iat"])
	}
	iat, err := iatNum.Int64()
	if err != nil {
		t.Fatalf("JWT iat parse: %v", err)
	}
	expNum, ok := claims["exp"].(json.Number)
	if !ok {
		t.Fatalf("JWT exp missing or unexpected type %T", claims["exp"])
	}
	exp, err := expNum.Int64()
	if err != nil {
		t.Fatalf("JWT exp parse: %v", err)
	}

	minIAT := minNow.Add(-75 * time.Second).Unix()
	maxIAT := maxNow.Add(-45 * time.Second).Unix()
	if iat < minIAT || iat > maxIAT {
		t.Fatalf("JWT iat = %d outside expected skew window [%d, %d]", iat, minIAT, maxIAT)
	}
	minEXP := minNow.Add(8*time.Minute + 45*time.Second).Unix()
	maxEXP := maxNow.Add(9*time.Minute + 15*time.Second).Unix()
	if exp < minEXP || exp > maxEXP || exp <= iat {
		t.Fatalf("JWT exp = %d outside expected window [%d, %d] (iat=%d)", exp, minEXP, maxEXP, iat)
	}

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode JWT signature: %v", err)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("RS256 signature verification failed: %v", err)
	}
	return tok
}

func assertAppErrorScrubbed(t *testing.T, err error, secrets ...string) {
	t.Helper()
	if err == nil {
		t.Fatal("expected non-nil error")
	}
	msg := err.Error()
	pemBegin := "-----BEGIN " + "PRIVATE KEY-----"
	rsaBegin := "-----BEGIN " + "RSA PRIVATE KEY-----"
	if strings.Contains(msg, pemBegin) || strings.Contains(msg, rsaBegin) {
		t.Fatalf("error leaked PEM header: %s", msg)
	}
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		if strings.Contains(msg, sec) {
			t.Fatal("error leaked secret material")
		}
		for _, line := range strings.Split(strings.ReplaceAll(sec, "\r\n", "\n"), "\n") {
			if len(line) >= 16 && strings.Contains(msg, line) {
				t.Fatal("error leaked multi-line secret fragment")
			}
		}
	}
}

func TestGitHubAppNewValidation(t *testing.T) {
	ctx := context.Background()
	_, pkcs1PEM, _ := generateAppKeys(t)
	st := newTestStore(t, "app-key", pkcs1PEM)

	badProfiles := []struct {
		name    string
		profile model.AuthProfile
		store   secret.Store
	}{
		{
			name:    "nil-store",
			profile: model.AuthProfile{Kind: "github-app", AppID: 42, InstallationID: 84, PrivateKeySecret: "app-key"},
			store:   nil,
		},
		{
			name:    "zero-app-id",
			profile: model.AuthProfile{Kind: "github-app", AppID: 0, InstallationID: 84, PrivateKeySecret: "app-key"},
			store:   st,
		},
		{
			name:    "negative-app-id",
			profile: model.AuthProfile{Kind: "github-app", AppID: -1, InstallationID: 84, PrivateKeySecret: "app-key"},
			store:   st,
		},
		{
			name:    "negative-installation-id",
			profile: model.AuthProfile{Kind: "github-app", AppID: 42, InstallationID: -7, PrivateKeySecret: "app-key"},
			store:   st,
		},
		{
			name:    "empty-private-key-secret",
			profile: model.AuthProfile{Kind: "github-app", AppID: 42, InstallationID: 84, PrivateKeySecret: "   "},
			store:   st,
		},
		{
			name:    "invalid-base-url",
			profile: model.AuthProfile{Kind: "github-app", AppID: 42, InstallationID: 84, PrivateKeySecret: "app-key", BaseURL: "://bad"},
			store:   st,
		},
	}

	for _, tc := range badProfiles {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := github.New(tc.profile, tc.store, nil); err == nil {
				t.Fatalf("github.New(%s) expected error, got nil", tc.name)
			}
		})
	}

	t.Run("zero-installation-id-accepted", func(t *testing.T) {
		fg, err := github.New(model.AuthProfile{
			Kind:             "github-app",
			AppID:            42,
			InstallationID:   0,
			PrivateKeySecret: "app-key",
		}, st, nil)
		if err != nil || fg == nil {
			t.Fatalf("github.New(zero installation_id) = (%v, %v), want non-nil adapter", fg, err)
		}
	})

	t.Run("missing-secret-returns-err-secret-not-found", func(t *testing.T) {
		emptyStore := secret.NewMemoryStore()
		f, err := github.New(model.AuthProfile{
			Kind:             "github-app",
			AppID:            42,
			InstallationID:   84,
			PrivateKeySecret: "app-key",
			BaseURL:          "http://127.0.0.1:1",
		}, emptyStore, nil)
		if err != nil {
			if !errors.Is(err, model.ErrSecretNotFound) {
				t.Fatalf("github.New missing secret err = %v, want ErrSecretNotFound", err)
			}
			return
		}
		if _, err := f.GitToken(ctx); !errors.Is(err, model.ErrSecretNotFound) {
			t.Fatalf("GitToken missing secret err = %v, want ErrSecretNotFound", err)
		}
		if _, err := f.WhoAmI(ctx); !errors.Is(err, model.ErrSecretNotFound) {
			t.Fatalf("WhoAmI missing secret err = %v, want ErrSecretNotFound", err)
		}
	})

	badPEMs := []struct {
		name string
		val  string
	}{
		{name: "non-pem-text", val: "not-a-valid-pem-payload-secret-123456"},
		{name: "wrong-pem-type", val: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("invalid-der-bytes-123456")}))},
		{name: "corrupt-der-bytes", val: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE " + "KEY", Bytes: []byte("corrupt-asn1-payload-123456")}))},
	}

	for _, tc := range badPEMs {
		t.Run("invalid-pem/"+tc.name, func(t *testing.T) {
			badStore := newTestStore(t, "app-key", tc.val)
			f, err := github.New(model.AuthProfile{
				Kind:             "github-app",
				AppID:            42,
				InstallationID:   84,
				PrivateKeySecret: "app-key",
				BaseURL:          "http://127.0.0.1:1",
			}, badStore, nil)
			if err != nil {
				assertAppErrorScrubbed(t, err, tc.val)
				return
			}
			_, tokErr := f.GitToken(ctx)
			assertAppErrorScrubbed(t, tokErr, tc.val)
			_, whoErr := f.WhoAmI(ctx)
			assertAppErrorScrubbed(t, whoErr, tc.val)
		})
	}
}

func TestGitHubAppPKCS1AndPKCS8WhoAmIAndGitToken(t *testing.T) {
	ctx := context.Background()
	key, pkcs1PEM, pkcs8PEM := generateAppKeys(t)

	for _, tc := range []struct {
		name string
		pem  string
		slug string
		tok  string
	}{
		{name: "pkcs1", pem: pkcs1PEM, slug: "review-app-one", tok: syntheticInstToken("Pkcs1Key11")},
		{name: "pkcs8", pem: pkcs8PEM, slug: "review-app-two", tok: syntheticInstToken("Pkcs8Key22")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var appCalls, tokenCalls atomic.Int32
			var windowMu sync.Mutex
			minNow := time.Now()
			maxNow := minNow

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				windowMu.Lock()
				lo, hi := minNow, maxNow
				windowMu.Unlock()

				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/app":
					appCalls.Add(1)
					verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, lo, hi)
					_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "slug": tc.slug, "name": "Review App"})
				case r.Method == http.MethodPost && r.URL.Path == "/app/installations/84/access_tokens":
					tokenCalls.Add(1)
					verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, lo, hi)
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"token":      tc.tok,
						"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
					})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			st := newTestStore(t, "app-key", tc.pem)
			f, err := github.New(model.AuthProfile{
				Kind:             "github-app",
				AppID:            42,
				InstallationID:   84,
				PrivateKeySecret: "app-key",
				BaseURL:          srv.URL,
			}, st, srv.Client())
			if err != nil {
				t.Fatalf("github.New: %v", err)
			}
			var _ forge.Forge = f
			if f.Name() != "github-app" {
				t.Fatalf("Name() = %q, want github-app", f.Name())
			}

			windowMu.Lock()
			minNow = time.Now()
			maxNow = minNow.Add(5 * time.Second)
			windowMu.Unlock()

			id, err := f.WhoAmI(ctx)
			if err != nil {
				t.Fatalf("WhoAmI: %v", err)
			}
			wantID := model.Identity{Login: tc.slug + "[bot]", AppSlug: tc.slug, IsApp: true}
			if id != wantID {
				t.Fatalf("WhoAmI = %+v, want %+v", id, wantID)
			}

			tok, err := f.GitToken(ctx)
			if err != nil {
				t.Fatalf("GitToken: %v", err)
			}
			if tok != tc.tok {
				t.Fatalf("GitToken = %q, want %q", tok, tc.tok)
			}
			if appCalls.Load() != 1 || tokenCalls.Load() != 1 {
				t.Fatalf("unexpected endpoint call counts: app=%d tokens=%d", appCalls.Load(), tokenCalls.Load())
			}
		})
	}
}

func TestGitHubAppTokenCacheExpiryAndRotation(t *testing.T) {
	ctx := context.Background()

	t.Run("caches_until_5m_before_expiry_and_refreshes_under_5m", func(t *testing.T) {
		key, pkcs1PEM, _ := generateAppKeys(t)
		tokLong := syntheticInstToken("LongLived1")
		tokShort := syntheticInstToken("ShortLive2")
		tokRefreshed := syntheticInstToken("Refreshed3")

		type tokenResp struct {
			tok string
			ttl time.Duration
		}
		var mu sync.Mutex
		queue := []tokenResp{
			{tok: tokLong, ttl: 30 * time.Minute},
			{tok: tokShort, ttl: 4 * time.Minute},
			{tok: tokRefreshed, ttl: time.Hour},
		}
		var calls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/app/installations/84/access_tokens" {
				http.NotFound(w, r)
				return
			}
			now := time.Now()
			verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
			calls.Add(1)
			mu.Lock()
			item := queue[0]
			queue = queue[1:]
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      item.tok,
				"expires_at": time.Now().Add(item.ttl).UTC().Format(time.RFC3339),
			})
		}))
		defer srv.Close()

		st := newTestStore(t, "app-key", pkcs1PEM)
		f, err := github.New(model.AuthProfile{
			Kind:             "github-app",
			AppID:            42,
			InstallationID:   84,
			PrivateKeySecret: "app-key",
			BaseURL:          srv.URL,
		}, st, srv.Client())
		if err != nil {
			t.Fatalf("github.New: %v", err)
		}

		// 30m TTL hits RAM cache on second call.
		if got, err := f.GitToken(ctx); err != nil || got != tokLong {
			t.Fatalf("1st GitToken = (%q, %v), want %q", got, err, tokLong)
		}
		if got, err := f.GitToken(ctx); err != nil || got != tokLong {
			t.Fatalf("2nd GitToken = (%q, %v), want %q", got, err, tokLong)
		}
		if calls.Load() != 1 {
			t.Fatalf("expected 1 token exchange while >=5m left, got %d", calls.Load())
		}

		// Force a rotation with the same key bytes to consume the 4m TTL entry.
		if err := st.Set(ctx, "app-key", []byte(pkcs1PEM)); err != nil {
			t.Fatalf("st.Set same key: %v", err)
		}
		if got, err := f.GitToken(ctx); err != nil || got != tokShort {
			t.Fatalf("3rd GitToken = (%q, %v), want %q", got, err, tokShort)
		}
		if calls.Load() != 2 {
			t.Fatalf("expected 2nd token exchange after secret generation bump, got %d", calls.Load())
		}

		// < 5m left must trigger immediate refresh on the next GitToken call.
		if got, err := f.GitToken(ctx); err != nil || got != tokRefreshed {
			t.Fatalf("4th GitToken (under 5m left) = (%q, %v), want %q", got, err, tokRefreshed)
		}
		if calls.Load() != 3 {
			t.Fatalf("expected 3rd token exchange when <5m left, got %d", calls.Load())
		}

		// 1h TTL caches again.
		if got, err := f.GitToken(ctx); err != nil || got != tokRefreshed {
			t.Fatalf("5th GitToken = (%q, %v), want %q", got, err, tokRefreshed)
		}
		if calls.Load() != 3 {
			t.Fatalf("expected cached 1h token (calls=%d)", calls.Load())
		}
	})

	t.Run("rotation_invalidates_immediately_and_isolates_installation_ids", func(t *testing.T) {
		key1, pkcs1PEM1, _ := generateAppKeys(t)
		key2, _, pkcs8PEM2 := generateAppKeys(t)
		tok84v1 := syntheticInstToken("Inst84V1aa")
		tok84v2 := syntheticInstToken("Inst84V2bb")
		tok85v1 := syntheticInstToken("Inst85V1cc")

		var useKey2 atomic.Bool
		var appCalls, calls84, calls85 atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			now := time.Now()
			pub := &key1.PublicKey
			slug := "app-v1"
			if useKey2.Load() {
				pub = &key2.PublicKey
				slug = "app-v2"
			}
			verifyAppJWT(t, r.Header.Get("Authorization"), pub, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/app":
				appCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "slug": slug})
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/84/access_tokens":
				n := calls84.Add(1)
				tok := tok84v1
				if n > 1 || useKey2.Load() {
					tok = tok84v2
				}
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":      tok,
					"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				})
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/85/access_tokens":
				calls85.Add(1)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":      tok85v1,
					"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		st := newTestStore(t, "app-key", pkcs1PEM1)
		f84, err := github.New(model.AuthProfile{
			Kind: "github-app", AppID: 42, InstallationID: 84, PrivateKeySecret: "app-key", BaseURL: srv.URL,
		}, st, srv.Client())
		if err != nil {
			t.Fatalf("github.New f84: %v", err)
		}
		f85, err := github.New(model.AuthProfile{
			Kind: "github-app", AppID: 42, InstallationID: 85, PrivateKeySecret: "app-key", BaseURL: srv.URL,
		}, st, srv.Client())
		if err != nil {
			t.Fatalf("github.New f85: %v", err)
		}

		if got, err := f84.GitToken(ctx); err != nil || got != tok84v1 {
			t.Fatalf("f84 initial GitToken = (%q, %v)", got, err)
		}
		if got, err := f85.GitToken(ctx); err != nil || got != tok85v1 {
			t.Fatalf("f85 initial GitToken = (%q, %v)", got, err)
		}
		if id, err := f84.WhoAmI(ctx); err != nil || id.Login != "app-v1[bot]" {
			t.Fatalf("f84 initial WhoAmI = (%+v, %v)", id, err)
		}

		// Rotate key in store: cache must invalidate immediately despite 1h TTL.
		useKey2.Store(true)
		if err := st.Set(ctx, "app-key", []byte(pkcs8PEM2)); err != nil {
			t.Fatalf("rotate key: %v", err)
		}
		if got, err := f84.GitToken(ctx); err != nil || got != tok84v2 {
			t.Fatalf("f84 rotated GitToken = (%q, %v), want %q", got, err, tok84v2)
		}
		if calls84.Load() != 2 || calls85.Load() != 1 {
			t.Fatalf("unexpected installation call counts: 84=%d 85=%d", calls84.Load(), calls85.Load())
		}
		if id, err := f84.WhoAmI(ctx); err != nil || id.Login != "app-v2[bot]" || !id.IsApp {
			t.Fatalf("f84 rotated WhoAmI = (%+v, %v)", id, err)
		}

		// Brief concurrent check under -race.
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if got, err := f84.GitToken(ctx); err != nil || got != tok84v2 {
					t.Errorf("concurrent GitToken = (%q, %v)", got, err)
				}
				if id, err := f84.WhoAmI(ctx); err != nil || id.Login != "app-v2[bot]" {
					t.Errorf("concurrent WhoAmI = (%+v, %v)", id, err)
				}
			}()
		}
		wg.Wait()
	})
}

func TestGitHubAppForgeOpsAndErrorScrubbing(t *testing.T) {
	ctx := context.Background()
	key, pkcs1PEM, pkcs8PEM := generateAppKeys(t)
	instTok := syntheticInstToken("OpsBearer1")
	const sha = "0123456789abcdef0123456789abcdef01234567"

	var appStatus atomic.Int32
	var tokenStatus atomic.Int32
	var prStatus atomic.Int32
	appStatus.Store(http.StatusOK)
	tokenStatus.Store(http.StatusCreated)
	prStatus.Store(http.StatusOK)

	var mu sync.Mutex
	var lastJWT string
	var repoAuthHeaders []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			now := time.Now()
			jwtStr := verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
			mu.Lock()
			lastJWT = jwtStr
			mu.Unlock()
			st := int(appStatus.Load())
			w.WriteHeader(st)
			if st == http.StatusOK {
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "slug": "ops-app"})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "bad jwt " + jwtStr + " " + pkcs1PEM})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/84/access_tokens":
			now := time.Now()
			jwtStr := verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
			mu.Lock()
			lastJWT = jwtStr
			mu.Unlock()
			st := int(tokenStatus.Load())
			w.WriteHeader(st)
			if st == http.StatusCreated {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":      instTok,
					"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "exchange rejected " + jwtStr + " " + pkcs8PEM})
			}
		default:
			auth := r.Header.Get("Authorization")
			mu.Lock()
			repoAuthHeaders = append(repoAuthHeaders, auth)
			mu.Unlock()
			if auth != "Bearer "+instTok {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "unauthorized"})
				return
			}
			switch r.URL.Path {
			case "/repos/acme/api":
				_, _ = w.Write([]byte(`{"full_name":"acme/api"}`))
			case "/repos/acme/api/pulls/7":
				st := int(prStatus.Load())
				w.WriteHeader(st)
				if st == http.StatusOK {
					_, _ = w.Write([]byte(`{
						"number": 7,
						"title": "App PR",
						"body": "Closes #14",
						"draft": false,
						"updated_at": "2026-03-01T12:00:00Z",
						"user": {"login": "alice", "type": "User"},
						"head": {"sha": "` + sha + `", "ref": "feat/app"},
						"base": {"ref": "v2"},
						"labels": [],
						"assignees": []
					}`))
				} else {
					_ = json.NewEncoder(w).Encode(map[string]string{"message": "boom Bearer " + instTok + " " + pkcs1PEM})
				}
			case "/repos/acme/api/actions/runs":
				_, _ = w.Write([]byte(`{"workflow_runs":[{"name":"CI","status":"completed","conclusion":"success"}]}`))
			case "/repos/acme/api/commits/" + sha + "/check-runs":
				_, _ = w.Write([]byte(`{"check_runs":[{"name":"lint","status":"completed","conclusion":"success"}]}`))
			case "/repos/acme/api/commits/" + sha + "/status":
				_, _ = w.Write([]byte(`{"state":"success","statuses":[]}`))
			case "/repos/acme/api/pulls/7/reviews":
				_, _ = w.Write([]byte(`[{"id":1,"user":{"login":"ops-app[bot]"},"commit_id":"` + sha + `","state":"APPROVED","body":"ok","submitted_at":"2026-03-01T12:05:00Z"}]`))
			default:
				http.NotFound(w, r)
			}
		}
	}))
	defer srv.Close()

	st := newTestStore(t, "app-key", pkcs1PEM)
	f, err := github.New(model.AuthProfile{
		Kind:             "github-app",
		AppID:            42,
		InstallationID:   84,
		PrivateKeySecret: "app-key",
		BaseURL:          srv.URL,
	}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	if err := f.Health(ctx, ""); err != nil {
		t.Fatalf("Health(\"\"): %v", err)
	}
	if err := f.Health(ctx, "acme/api"); err != nil {
		t.Fatalf("Health(acme/api): %v", err)
	}
	pr, err := f.GetPR(ctx, "acme/api", 7)
	if err != nil || pr.Number != 7 || pr.HeadSHA != sha {
		t.Fatalf("GetPR(7) = (%+v, %v)", pr, err)
	}
	ci, err := f.GetCIStatus(ctx, "acme/api", sha)
	if err != nil || ci.State != model.CISettled {
		t.Fatalf("GetCIStatus = (%+v, %v)", ci, err)
	}
	revs, err := f.ListReviews(ctx, "acme/api", 7)
	if err != nil || len(revs) != 1 || revs[0].Author != "ops-app[bot]" {
		t.Fatalf("ListReviews = (%+v, %v)", revs, err)
	}

	mu.Lock()
	if len(repoAuthHeaders) < 5 {
		t.Fatalf("expected repo calls to authenticate with installation token, got %d calls", len(repoAuthHeaders))
	}
	for _, h := range repoAuthHeaders {
		if h != "Bearer "+instTok {
			t.Fatalf("repo endpoint received auth %q, want Bearer installation token", h)
		}
	}
	capturedJWT := lastJWT
	mu.Unlock()

	// Reject query/fragment injection before hitting HTTP.
	for _, badRepo := range []string{"acme/api?state=open", "acme/api#frag"} {
		if _, err := f.GetPR(ctx, badRepo, 7); err == nil {
			t.Fatalf("GetPR(%q) expected validation error", badRepo)
		}
		if err := f.Health(ctx, badRepo); err == nil {
			t.Fatalf("Health(%q) expected validation error", badRepo)
		}
	}

	// Scrubbing: repo endpoint failure must scrub installation token, key, and JWT.
	prStatus.Store(http.StatusInternalServerError)
	_, err = f.GetPR(ctx, "acme/api", 7)
	assertAppErrorScrubbed(t, err, instTok, pkcs1PEM, capturedJWT)

	// Scrubbing: token exchange failure must scrub key and JWT.
	tokenStatus.Store(http.StatusUnauthorized)
	if err := st.Set(ctx, "app-key", []byte(pkcs8PEM)); err != nil {
		t.Fatalf("rotate key for error scrub test: %v", err)
	}
	_, err = f.GitToken(ctx)
	mu.Lock()
	capturedJWT = lastJWT
	mu.Unlock()
	assertAppErrorScrubbed(t, err, instTok, pkcs8PEM, capturedJWT)

	// Scrubbing: GET /app failure must scrub key and JWT.
	appStatus.Store(http.StatusUnauthorized)
	_, err = f.WhoAmI(ctx)
	mu.Lock()
	capturedJWT = lastJWT
	mu.Unlock()
	assertAppErrorScrubbed(t, err, instTok, pkcs8PEM, capturedJWT)

	err = f.Health(ctx, "")
	mu.Lock()
	capturedJWT = lastJWT
	mu.Unlock()
	assertAppErrorScrubbed(t, err, instTok, pkcs8PEM, capturedJWT)
}

func TestGitHubAppContractExpectations(t *testing.T) {
	ctx := context.Background()
	key, pkcs1PEM, _ := generateAppKeys(t)
	instTok := syntheticInstToken("AppCtr5678")
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app":
			now := time.Now()
			verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "slug": "ctr-app"})
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/84/access_tokens":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      instTok,
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/pulls":
			if r.Header.Get("If-None-Match") == `"app-etag"` {
				w.Header().Set("ETag", `"app-etag"`)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"app-etag"`)
			w.Header().Set("X-RateLimit-Limit", "5000")
			w.Header().Set("X-RateLimit-Remaining", "4991")
			w.Header().Set("X-RateLimit-Reset", "1700002000")
			_, _ = w.Write([]byte(`[{"number":7,"title":"App PR","body":"","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"dev","type":"User"},"head":{"sha":"sha7","ref":"f/7"},"base":{"ref":"v2"},"labels":[],"assignees":[]}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/pulls/7/comments":
			_, _ = w.Write([]byte(`[{"id":21,"user":{"login":"alice"},"path":"a.go","body":"review note","created_at":"2026-03-01T12:01:00Z"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/api/issues/7/comments":
			_, _ = w.Write([]byte(`[{"id":31,"user":{"login":"bob"},"body":"issue note","created_at":"2026-03-01T12:02:00Z"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := newTestStore(t, "app-key", pkcs1PEM)
	fg, err := github.New(model.AuthProfile{
		Kind: "github-app", AppID: 42, InstallationID: 84, PrivateKeySecret: "app-key", BaseURL: srv.URL,
	}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}
	if fg.Name() != "github-app" {
		t.Fatalf("Name() = %q, want github-app", fg.Name())
	}

	res, err := fg.ListOpenPRs(ctx, "acme/api", forge.ListOptions{}, "")
	if err != nil || len(res.PRs) != 1 || res.ETag != `"app-etag"` || res.RateLimit.CoreRemaining != 4991 {
		t.Fatalf("ListOpenPRs = (%+v, %v)", res, err)
	}
	res304, err := fg.ListOpenPRs(ctx, "acme/api", forge.ListOptions{}, `"app-etag"`)
	if err != nil || !res304.NotModified {
		t.Fatalf("ListOpenPRs(304) = (%+v, %v)", res304, err)
	}
	if rc, err := fg.ListReviewComments(ctx, "acme/api", 7); err != nil || len(rc) != 1 || rc[0].Path != "a.go" {
		t.Fatalf("ListReviewComments = (%+v, %v)", rc, err)
	}
	if ic, err := fg.ListIssueComments(ctx, "acme/api", 7); err != nil || len(ic) != 1 || ic[0].Body != "issue note" {
		t.Fatalf("ListIssueComments = (%+v, %v)", ic, err)
	}
	before := hits.Load()
	if _, err := fg.GetPR(ctx, "acme/../evil", 7); err == nil || hits.Load() != before {
		t.Fatalf("GetPR(traversal) expected pre-HTTP error, hits=%d", hits.Load()-before)
	}
}

func TestGitHubAppContract(t *testing.T) {
	_, pkcs1PEM, pkcs8PEM := generateAppKeys(t)
	instTok1, instTok2 := syntheticInstToken("1"), syntheticInstToken("2")
	var st *secret.MemoryStore
	forgetest.RunContract(t, forgetest.ContractConfig{
		Name:                          "github-app",
		SupportsCheckRun:              true,
		SupportsSelfPRCommentFallback: false,
		ExpectedLogin:                 "review-app[bot]",
		ExpectedAppSlug:               "review-app",
		ExpectIsApp:                   true,
		ExpectedGitToken:              instTok1,
		SecretValues:                  []string{pkcs1PEM, pkcs8PEM, instTok1, instTok2},
		NewAdapter: func(t *testing.T, srv *forgetest.FixtureServer) forge.Forge {
			st = newTestStore(t, "app-key", pkcs1PEM)
			fg, err := github.New(model.AuthProfile{
				Kind: "github-app", AppID: 42, InstallationID: 84, PrivateKeySecret: "app-key", BaseURL: srv.URL,
			}, st, srv.Client())
			if err != nil {
				t.Fatalf("github.New: %v", err)
			}
			return fg
		},
		RotateSecret: func(t *testing.T, srv *forgetest.FixtureServer) (string, string) {
			if err := st.Set(context.Background(), "app-key", []byte(pkcs8PEM)); err != nil {
				t.Fatalf("store.Set: %v", err)
			}
			srv.SetAuth("", "rotated-app", instTok2)
			return "rotated-app[bot]", instTok2
		},
	})
}

func TestGitHubAppInstallationDiscoveryAndCaching(t *testing.T) {
	ctx := context.Background()

	t.Run("per_owner_discovery_pagination_caching_and_multi_owner", func(t *testing.T) {
		key, pkcs1PEM, _ := generateAppKeys(t)
		tokAcme := syntheticInstToken("Acme101")
		tokOther := syntheticInstToken("Other202")
		const sha = "0123456789abcdef0123456789abcdef01234567"

		var instCalls, acmeTokCalls, otherTokCalls, foreignCalls atomic.Int32
		foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			foreignCalls.Add(1)
			http.Error(w, "foreign server should not be called", http.StatusTeapot)
		}))
		defer foreignSrv.Close()

		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/app":
				now := time.Now()
				verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "slug": "discover-app"})
			case r.Method == http.MethodGet && r.URL.Path == "/app/installations":
				now := time.Now()
				verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
				instCalls.Add(1)
				if r.URL.Query().Get("page") == "2" {
					w.Header().Set("Link", `<`+foreignSrv.URL+`/app/installations?page=3>; rel="next"`)
					_ = json.NewEncoder(w).Encode([]map[string]any{
						{"id": 202, "account": map[string]any{"login": "Other"}},
					})
					return
				}
				w.Header().Set("Link", `<`+srv.URL+`/app/installations?page=2>; rel="next"`)
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 101, "account": map[string]any{"login": "Acme"}},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/101/access_tokens":
				now := time.Now()
				verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
				acmeTokCalls.Add(1)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":      tokAcme,
					"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				})
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/202/access_tokens":
				now := time.Now()
				verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
				otherTokCalls.Add(1)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"token":      tokOther,
					"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
				})
			case r.URL.Path == "/repos/acme/api/pulls/7":
				if r.Header.Get("Authorization") != "Bearer "+tokAcme {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte(`{"number":7,"title":"Acme PR","body":"","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"alice","type":"User"},"head":{"sha":"` + sha + `","ref":"f/7"},"base":{"ref":"main"},"labels":[],"assignees":[]}`))
			case r.URL.Path == "/repos/acme/api/pulls/7/reviews":
				if r.Header.Get("Authorization") != "Bearer "+tokAcme {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte(`[]`))
			case r.URL.Path == "/repos/other/lib/pulls/9":
				if r.Header.Get("Authorization") != "Bearer "+tokOther {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte(`{"number":9,"title":"Other PR","body":"","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"bob","type":"User"},"head":{"sha":"` + sha + `","ref":"f/9"},"base":{"ref":"main"},"labels":[],"assignees":[]}`))
			case r.URL.Path == "/repos/acme/api":
				if r.Header.Get("Authorization") != "Bearer "+tokAcme {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte(`{"full_name":"acme/api"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		st := newTestStore(t, "app-key", pkcs1PEM)
		f, err := github.New(model.AuthProfile{
			Kind:             "github-app",
			AppID:            42,
			PrivateKeySecret: "app-key",
			BaseURL:          srv.URL,
		}, st, srv.Client())
		if err != nil {
			t.Fatalf("github.New: %v", err)
		}

		// Health(ctx, "") and WhoAmI(ctx) succeed via GET /app without hitting /app/installations or /access_tokens.
		if err := f.Health(ctx, ""); err != nil {
			t.Fatalf("Health(\"\"): %v", err)
		}
		if id, err := f.WhoAmI(ctx); err != nil || id.Login != "discover-app[bot]" || !id.IsApp {
			t.Fatalf("WhoAmI = (%+v, %v)", id, err)
		}
		if instCalls.Load() != 0 || acmeTokCalls.Load() != 0 || otherTokCalls.Load() != 0 {
			t.Fatalf("Health(\"\")/WhoAmI unexpectedly hit installations=%d acme=%d other=%d", instCalls.Load(), acmeTokCalls.Load(), otherTokCalls.Load())
		}

		// GitToken without repo context fails cleanly when installation_id is omitted.
		if _, err := f.GitToken(ctx); err == nil {
			t.Fatal("GitToken without repo context expected error when installation_id is omitted")
		}

		// First repo call discovers paginated installations (2 pages) and caches per-owner installation IDs + tokens.
		pr7, err := f.GetPR(ctx, "acme/api", 7)
		if err != nil || pr7.Number != 7 {
			t.Fatalf("GetPR(acme/api, 7) = (%+v, %v)", pr7, err)
		}
		if _, err := f.ListReviews(ctx, "acme/api", 7); err != nil {
			t.Fatalf("ListReviews(acme/api, 7): %v", err)
		}
		// Second owner uses discovered installation 202 from page 2 and caches its token independently.
		pr9, err := f.GetPR(ctx, "other/lib", 9)
		if err != nil || pr9.Number != 9 {
			t.Fatalf("GetPR(other/lib, 9) = (%+v, %v)", pr9, err)
		}
		// Returning to first owner hits cached token without re-exchanging or re-discovering.
		if err := f.Health(ctx, "acme/api"); err != nil {
			t.Fatalf("Health(acme/api): %v", err)
		}
		if instCalls.Load() != 2 || acmeTokCalls.Load() != 1 || otherTokCalls.Load() != 1 {
			t.Fatalf("unexpected call counts: installations=%d acmeTok=%d otherTok=%d", instCalls.Load(), acmeTokCalls.Load(), otherTokCalls.Load())
		}
		if foreignCalls.Load() != 0 {
			t.Fatalf("foreign Link URL was requested %d times", foreignCalls.Load())
		}
		// Unknown owner fails cleanly after checking installations (without hitting foreign link).
		if _, err := f.GetPR(ctx, "org/missing", 1); err == nil {
			t.Fatal("expected error for owner without installation")
		}
	})

	t.Run("rotation_invalidates_discovered_installations_and_tokens", func(t *testing.T) {
		key1, pkcs1PEM1, _ := generateAppKeys(t)
		key2, _, pkcs8PEM2 := generateAppKeys(t)
		tokV1 := syntheticInstToken("RotV1_111")
		tokV2 := syntheticInstToken("RotV2_222")

		var rotated atomic.Bool
		var instCalls, tok101Calls, tok303Calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			now := time.Now()
			pub := &key1.PublicKey
			if rotated.Load() {
				pub = &key2.PublicKey
			}
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/app/installations":
				verifyAppJWT(t, r.Header.Get("Authorization"), pub, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
				instCalls.Add(1)
				id := 101
				if rotated.Load() {
					id = 303
				}
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": id, "account": map[string]any{"login": "acme"}},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/101/access_tokens":
				verifyAppJWT(t, r.Header.Get("Authorization"), pub, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
				tok101Calls.Add(1)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"token": tokV1, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/303/access_tokens":
				verifyAppJWT(t, r.Header.Get("Authorization"), pub, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
				tok303Calls.Add(1)
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"token": tokV2, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
			case r.URL.Path == "/repos/acme/api/pulls/7":
				wantTok := tokV1
				if rotated.Load() {
					wantTok = tokV2
				}
				if r.Header.Get("Authorization") != "Bearer "+wantTok {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_, _ = w.Write([]byte(`{"number":7,"title":"PR","body":"","draft":false,"updated_at":"2026-03-01T12:00:00Z","user":{"login":"alice","type":"User"},"head":{"sha":"0123456789abcdef0123456789abcdef01234567","ref":"f/7"},"base":{"ref":"main"},"labels":[],"assignees":[]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		st := newTestStore(t, "app-key", pkcs1PEM1)
		f, err := github.New(model.AuthProfile{
			Kind:             "github-app",
			AppID:            42,
			PrivateKeySecret: "app-key",
			BaseURL:          srv.URL,
		}, st, srv.Client())
		if err != nil {
			t.Fatalf("github.New: %v", err)
		}
		if _, err := f.GetPR(ctx, "acme/api", 7); err != nil {
			t.Fatalf("initial GetPR: %v", err)
		}

		// Rotate secret: cached installation IDs and tokens must invalidate immediately.
		rotated.Store(true)
		if err := st.Set(ctx, "app-key", []byte(pkcs8PEM2)); err != nil {
			t.Fatalf("store.Set rotate: %v", err)
		}
		if _, err := f.GetPR(ctx, "acme/api", 7); err != nil {
			t.Fatalf("post-rotation GetPR: %v", err)
		}
		if instCalls.Load() != 2 || tok101Calls.Load() != 1 || tok303Calls.Load() != 1 {
			t.Fatalf("unexpected rotation counts: inst=%d tok101=%d tok303=%d", instCalls.Load(), tok101Calls.Load(), tok303Calls.Load())
		}
	})

	t.Run("explicit_override_and_multi_profile_isolation", func(t *testing.T) {
		key1, pkcs1PEM1, _ := generateAppKeys(t)
		key2, _, pkcs8PEM2 := generateAppKeys(t)
		tokAuto1 := syntheticInstToken("Auto1_101")
		tokAuto2 := syntheticInstToken("Auto2_404")
		tokPinned := syntheticInstToken("Pin_999")

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/app":
				auth := r.Header.Get("Authorization")
				now := time.Now()
				parts := strings.Split(strings.TrimPrefix(auth, "Bearer "), ".")
				if len(parts) != 3 {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				pay, _ := base64.RawURLEncoding.DecodeString(parts[1])
				if strings.Contains(string(pay), `"iss":"77"`) {
					verifyAppJWT(t, auth, &key2.PublicKey, 77, now.Add(-5*time.Second), now.Add(5*time.Second))
					_ = json.NewEncoder(w).Encode(map[string]any{"id": 77, "slug": "app-77"})
					return
				}
				verifyAppJWT(t, auth, &key1.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
				_ = json.NewEncoder(w).Encode(map[string]any{"id": 42, "slug": "app-42"})
			case r.Method == http.MethodGet && r.URL.Path == "/app/installations":
				auth := r.Header.Get("Authorization")
				now := time.Now()
				// Check which app signed the JWT.
				if strings.HasPrefix(auth, "Bearer ") {
					// Distinguish app 42 vs app 77 by trying verification.
					if err := func() error {
						parts := strings.Split(strings.TrimPrefix(auth, "Bearer "), ".")
						if len(parts) != 3 {
							return errors.New("bad jwt")
						}
						pay, _ := base64.RawURLEncoding.DecodeString(parts[1])
						if strings.Contains(string(pay), `"iss":"77"`) {
							verifyAppJWT(t, auth, &key2.PublicKey, 77, now.Add(-5*time.Second), now.Add(5*time.Second))
							_ = json.NewEncoder(w).Encode([]map[string]any{
								{"id": 404, "account": map[string]any{"login": "acme"}},
							})
							return nil
						}
						verifyAppJWT(t, auth, &key1.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
						_ = json.NewEncoder(w).Encode([]map[string]any{
							{"id": 101, "account": map[string]any{"login": "acme"}},
						})
						return nil
					}(); err != nil {
						t.Fatal(err)
					}
				}
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/101/access_tokens":
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"token": tokAuto1, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/404/access_tokens":
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"token": tokAuto2, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
			case r.Method == http.MethodPost && r.URL.Path == "/app/installations/999/access_tokens":
				w.WriteHeader(http.StatusCreated)
				_ = json.NewEncoder(w).Encode(map[string]any{"token": tokPinned, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
			case r.URL.Path == "/repos/acme/api":
				_, _ = w.Write([]byte(`{"full_name":"acme/api"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		st := secret.NewMemoryStore()
		if err := st.Set(ctx, "app-key-1", []byte(pkcs1PEM1)); err != nil {
			t.Fatalf("set key1: %v", err)
		}
		if err := st.Set(ctx, "app-key-2", []byte(pkcs8PEM2)); err != nil {
			t.Fatalf("set key2: %v", err)
		}

		fAuto1, err := github.New(model.AuthProfile{Kind: "github-app", AppID: 42, PrivateKeySecret: "app-key-1", BaseURL: srv.URL}, st, srv.Client())
		if err != nil {
			t.Fatalf("new fAuto1: %v", err)
		}
		fAuto2, err := github.New(model.AuthProfile{Kind: "github-app", AppID: 77, PrivateKeySecret: "app-key-2", BaseURL: srv.URL}, st, srv.Client())
		if err != nil {
			t.Fatalf("new fAuto2: %v", err)
		}
		fPinned, err := github.New(model.AuthProfile{Kind: "github-app", AppID: 42, InstallationID: 999, PrivateKeySecret: "app-key-1", BaseURL: srv.URL}, st, srv.Client())
		if err != nil {
			t.Fatalf("new fPinned: %v", err)
		}

		if err := fAuto1.Health(ctx, "acme/api"); err != nil {
			t.Fatalf("fAuto1.Health: %v", err)
		}
		if err := fAuto2.Health(ctx, "acme/api"); err != nil {
			t.Fatalf("fAuto2.Health: %v", err)
		}
		// Pinned profile must still honor explicit installation_id=999 even without repo context.
		if tok, err := fPinned.GitToken(ctx); err != nil || tok != tokPinned {
			t.Fatalf("fPinned.GitToken = (%q, %v), want %q", tok, err, tokPinned)
		}
		if tok, err := fAuto1.GitToken(forge.WithRepo(ctx, "acme/api")); err != nil || tok != tokAuto1 {
			t.Fatalf("fAuto1.GitToken(WithRepo) = (%q, %v), want %q", tok, err, tokAuto1)
		}
		if tok, err := fAuto2.GitToken(forge.WithRepo(ctx, "acme/api")); err != nil || tok != tokAuto2 {
			t.Fatalf("fAuto2.GitToken(WithRepo) = (%q, %v), want %q", tok, err, tokAuto2)
		}
	})

	t.Run("discovery_error_scrubs_jwt_and_private_key", func(t *testing.T) {
		key, pkcs1PEM, _ := generateAppKeys(t)
		var mu sync.Mutex
		var capturedJWT string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/app":
				now := time.Now()
				jwtStr := verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
				mu.Lock()
				capturedJWT = jwtStr
				mu.Unlock()
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "bad app jwt " + jwtStr + " " + pkcs1PEM})
			case "/app/installations":
				now := time.Now()
				jwtStr := verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
				mu.Lock()
				capturedJWT = jwtStr
				mu.Unlock()
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": "boom " + jwtStr + " " + pkcs1PEM})
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		st := newTestStore(t, "app-key", pkcs1PEM)
		f, err := github.New(model.AuthProfile{Kind: "github-app", AppID: 42, PrivateKeySecret: "app-key", BaseURL: srv.URL}, st, srv.Client())
		if err != nil {
			t.Fatalf("github.New: %v", err)
		}

		_, err = f.GetPR(ctx, "acme/api", 7)
		mu.Lock()
		jwt1 := capturedJWT
		mu.Unlock()
		assertAppErrorScrubbed(t, err, pkcs1PEM, jwt1)

		err = f.Health(ctx, "")
		mu.Lock()
		jwt2 := capturedJWT
		mu.Unlock()
		assertAppErrorScrubbed(t, err, pkcs1PEM, jwt2)
	})
}

func TestAddCommentReactionGitHubAppAutoDiscovery(t *testing.T) {
	key, pkcs1PEM, _ := generateAppKeys(t)
	instTok := syntheticInstToken("ReactAuto1")
	var instCalls, tokCalls, reactCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/app/installations":
			now := time.Now()
			verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
			instCalls.Add(1)
			_, _ = w.Write([]byte(`[{"id":101,"account":{"login":"acme"}}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/app/installations/101/access_tokens":
			now := time.Now()
			verifyAppJWT(t, r.Header.Get("Authorization"), &key.PublicKey, 42, now.Add(-5*time.Second), now.Add(5*time.Second))
			tokCalls.Add(1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"token":      instTok,
				"expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
			})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/api/pulls/comments/21/reactions":
			if r.Header.Get("Authorization") != "Bearer "+instTok {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var payload struct {
				Content string `json:"content"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Errorf("decode reaction payload: %v", err)
			}
			if payload.Content != "eyes" {
				t.Errorf("payload.Content = %q, want %q", payload.Content, "eyes")
			}
			reactCalls.Add(1)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":1,"content":"eyes"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	st := newTestStore(t, "app-key", pkcs1PEM)
	f, err := github.New(model.AuthProfile{
		Kind: "github-app", AppID: 42, PrivateKeySecret: "app-key", BaseURL: srv.URL,
	}, st, srv.Client())
	if err != nil {
		t.Fatalf("github.New: %v", err)
	}

	if err := f.AddCommentReaction(context.Background(), "acme/api", 21, "eyes", true); err != nil {
		t.Fatalf("AddCommentReaction(auto-discovery): %v", err)
	}
	if instCalls.Load() != 1 || tokCalls.Load() != 1 || reactCalls.Load() != 1 {
		t.Fatalf("unexpected call counts: inst=%d tok=%d react=%d", instCalls.Load(), tokCalls.Load(), reactCalls.Load())
	}
}
