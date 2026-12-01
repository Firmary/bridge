package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Firmary/bridge/internal/update"
)

// pinTestKey pins a fresh update key for the test and puts its private half in LINK_UPDATE_SIGNING_KEY.
func pinTestKey(t *testing.T) ed25519.PrivateKey {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	saved := update.PublicKeys
	update.PublicKeys = append([]string{base64.StdEncoding.EncodeToString(pub)}, saved...)
	t.Cleanup(func() { update.PublicKeys = saved })
	t.Setenv("LINK_UPDATE_SIGNING_KEY", base64.StdEncoding.EncodeToString(priv.Seed()))
	return priv
}

// release writes manifest.json and manifest.json.sig, signed by key, offering 0.3.4 from url.
func release(t *testing.T, key ed25519.PrivateKey, url string) string {
	dir := t.TempDir()
	m := update.Manifest{Schema: 1, Sequence: 100, Expires: time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
		MinHelperVersion: "0.2.0", Helper: update.HelperRelease{Version: "0.3.4", RolloutPercent: 100,
			Platforms: map[string]update.HelperArtifact{"linux-x64": {URL: url, SHA256: strings.Repeat("a", 64)}}}}
	body, _ := json.Marshal(m)
	os.WriteFile(filepath.Join(dir, "manifest.json"), body, 0o644)
	os.WriteFile(filepath.Join(dir, "manifest.json.sig"), update.Sign(key, body), 0o644)
	return dir
}

// TestRefreshResignsOnlyWhatFirmarySigned: a manifest swapped on the release, signed by any other key or naming a
// download outside its own release, is never re-signed.
func TestRefreshResignsOnlyWhatFirmarySigned(t *testing.T) {
	key := pinTestKey(t)
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	own := update.DownloadURL("0.3.4", "firmary-link-linux-x64")

	for name, in := range map[string]string{
		"foreign key":      release(t, other, own),
		"foreign download": release(t, key, "https://evil.example/firmary-link-linux-x64"),
	} {
		out := t.TempDir()
		if err := refresh([]string{"--in", filepath.Join(in, "manifest.json"), "--out", out}); err == nil {
			t.Errorf("%s: re-signed", name)
		}
		if _, err := os.Stat(filepath.Join(out, "manifest.json")); err == nil {
			t.Errorf("%s: wrote a manifest", name)
		}
	}
	unsigned := release(t, key, own)
	os.Remove(filepath.Join(unsigned, "manifest.json.sig"))
	if refresh([]string{"--in", filepath.Join(unsigned, "manifest.json"), "--out", t.TempDir()}) == nil {
		t.Error("re-signed a manifest with no signature")
	}

	in, out := release(t, key, own), t.TempDir()
	if err := refresh([]string{"--in", filepath.Join(in, "manifest.json"), "--out", out}); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(filepath.Join(out, "manifest.json"))
	sig, _ := os.ReadFile(filepath.Join(out, "manifest.json.sig"))
	if err := update.Verify(body, sig, update.Keys()); err != nil {
		t.Fatal(err)
	}
	if m, _ := update.Parse(body); m.Sequence <= 100 || m.Helper.Platforms["linux-x64"].URL != own {
		t.Fatalf("refreshed %+v", m)
	}
}

// TestManifestNamesTheVersionsOwnRelease: every download a new manifest offers is in the Bridge release of its
// version.
func TestManifestNamesTheVersionsOwnRelease(t *testing.T) {
	pinTestKey(t)
	dist := t.TempDir()
	for _, p := range helperPlatforms {
		name := "firmary-link-" + p
		if strings.HasPrefix(p, "windows-") {
			name += ".exe"
		}
		os.WriteFile(filepath.Join(dist, name), []byte(p), 0o644)
	}
	if err := manifest([]string{"--version", "0.3.5", "--dist", dist, "--out", dist}); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(filepath.Join(dist, "manifest.json"))
	m, err := update.Parse(body)
	if err != nil || len(m.Helper.Platforms) != len(helperPlatforms) {
		t.Fatalf("%v %+v", err, m)
	}
	for p, a := range m.Helper.Platforms {
		if !strings.HasPrefix(a.URL, "https://github.com/Firmary/bridge/releases/download/v0.3.5/firmary-link-") {
			t.Errorf("%s: %s", p, a.URL)
		}
	}
}

// TestRefreshCarriesTheKillSwitches: a kill switch turned on in PostHog is signed into disabledAdapters; a manifest
// that says the same and isn't near expiry isn't re-signed; when PostHog can't answer, the signed list stays and
// refresh fails.
func TestRefreshCarriesTheKillSwitches(t *testing.T) {
	key := pinTestKey(t)
	t.Setenv("POSTHOG_FLAGS_SECRET_KEY", "phs_test")
	codeOn, down := false, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		rollout := func(on bool) map[string]any {
			return map[string]any{"groups": []any{map[string]any{"properties": []any{}, "rollout_percentage": map[bool]int{true: 100}[on]}}}
		}
		json.NewEncoder(w).Encode(map[string]any{"flags": []any{
			map[string]any{"key": "kill__bridge__helper-claude-code", "active": true, "filters": rollout(codeOn)},
			map[string]any{"key": "kill__bridge__helper-codex", "active": true, "filters": rollout(false)},
			map[string]any{"key": "kill__bridge__helper-antigravity", "active": true, "filters": rollout(codeOn)},
		}})
	}))
	t.Cleanup(srv.Close)
	saved := flagsURL
	flagsURL = srv.URL
	t.Cleanup(func() { flagsURL = saved })

	resign := func(in string, args ...string) (string, update.Manifest) {
		t.Helper()
		out := t.TempDir()
		if err := refresh(append([]string{"--in", filepath.Join(in, "manifest.json"), "--out", out}, args...)); (err != nil) != down {
			t.Fatalf("PostHog down %v: refresh error %v", down, err)
		}
		body, err := os.ReadFile(filepath.Join(out, "manifest.json"))
		if err != nil {
			return "", update.Manifest{}
		}
		m, _ := update.Parse(body)
		return out, m
	}

	codeOn = true
	paused, m := resign(release(t, key, update.DownloadURL("0.3.4", "firmary-link-linux-x64")))
	if !slices.Equal(m.DisabledAdapters, []string{"helper-claude-code", "helper-antigravity"}) {
		t.Fatalf("switch on: disabledAdapters %v", m.DisabledAdapters)
	}
	if out, _ := resign(paused, "--due-days", "7"); out != "" {
		t.Fatal("re-signed a manifest that hadn't changed")
	}
	down = true
	if _, m := resign(paused); !slices.Equal(m.DisabledAdapters, []string{"helper-claude-code", "helper-antigravity"}) {
		t.Fatalf("PostHog down: disabledAdapters %v", m.DisabledAdapters)
	}
}
