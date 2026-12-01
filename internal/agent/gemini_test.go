package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Firmary/bridge/internal/driver"
	"github.com/Firmary/bridge/internal/driver/antigravity"
	"github.com/Firmary/bridge/internal/protocol"
)

// TestGeminiWaitsForTheEarlierPersonsSignOut: while another person's Gemini profile is still on the computer (its
// sign-out didn't finish), the paired person's Gemini neither runs, reports a status nor signs in: on macOS and
// Windows agy's keychain could still answer with the earlier person's sign-in.
func TestGeminiWaitsForTheEarlierPersonsSignOut(t *testing.T) {
	a := &Agent{EnvDir: t.TempDir()}
	g := gemini{antigravity.New(antigravity.WithBinary(filepath.Join(t.TempDir(), "agy"))), a}
	me := driver.Profile{UserID: "me", Dir: filepath.Join(a.EnvDir, "profiles", "me", antigravity.ID)}
	if a.otherGemini("me") {
		t.Fatal("nobody else's profile yet")
	}
	if err := os.MkdirAll(filepath.Join(a.EnvDir, "profiles", "earlier", antigravity.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	var last protocol.StreamEvent
	err := g.Run(context.Background(), me, driver.Turn{}, func(e protocol.StreamEvent) { last = e })
	if !errors.Is(err, othersPending) || last.Pattern != "other_sign_in_pending" {
		t.Fatalf("run: %v %+v", err, last)
	}
	if _, err := g.Status(context.Background(), me); !errors.Is(err, othersPending) {
		t.Fatalf("status: %v", err)
	}
	if err := g.SignIn(context.Background(), me, driver.SignInPasteCode, driver.SignInUI{}); !errors.Is(err, othersPending) {
		t.Fatalf("sign-in: %v", err)
	}
}
