package agent

import (
	"context"
	"os"
	"path/filepath"

	"github.com/Firmary/bridge/internal/driver"
	"github.com/Firmary/bridge/internal/driver/antigravity"
	"github.com/Firmary/bridge/internal/protocol"
)

// gemini is the Gemini driver as the Link uses it for the paired person: nothing runs while another person's Gemini
// profile is still on this computer (a sign-out SignOutOthers couldn't finish). Each profile has its own HOME, but on
// macOS and Windows agy may keep its sign-in in the user's keychain or Credential Manager, which a HOME doesn't
// separate. Once the earlier person's sign-in is signed out with agy's own logout, nothing of theirs is left to
// answer for anyone else (Antigravity terms checklist T6). SignOutOthers tries that sign-out again at each connection
// to Firmary. Sign-out isn't held back.
type gemini struct {
	*antigravity.Driver
	a *Agent
}

// othersPending is the failure while another person's Gemini profile is still here.
var othersPending = &driver.Failure{Class: protocol.ClassAuth, Pattern: "other_sign_in_pending"}

// otherGemini reports whether a Gemini profile of someone other than user is still on this computer.
func (a *Agent) otherGemini(user string) bool {
	dir := filepath.Join(a.EnvDir, "profiles")
	users, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, u := range users {
		if u.Name() == user || !u.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(dir, u.Name(), antigravity.ID)); err == nil {
			return true
		}
	}
	return false
}

func (g gemini) Status(ctx context.Context, p driver.Profile) (driver.ProviderStatus, error) {
	if g.a.otherGemini(p.UserID) {
		v, _ := g.Installed()
		return driver.ProviderStatus{Installed: v}, othersPending
	}
	return g.Driver.Status(ctx, p)
}

func (g gemini) Run(ctx context.Context, p driver.Profile, t driver.Turn, emit func(protocol.StreamEvent)) error {
	if g.a.otherGemini(p.UserID) {
		emit(protocol.Error(othersPending.Class, othersPending.Pattern))
		return othersPending
	}
	return g.Driver.Run(ctx, p, t, emit)
}

func (g gemini) SignIn(ctx context.Context, p driver.Profile, kind string, ui driver.SignInUI) error {
	if g.a.otherGemini(p.UserID) {
		return othersPending
	}
	return g.Driver.SignIn(ctx, p, kind, ui)
}
