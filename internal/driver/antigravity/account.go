package antigravity

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Firmary/bridge/internal/driver"
)

// signedInAsRe finds the Google account in what `agy acp --login` prints once the person's code is accepted: agy
// 1.5.20 says "Successfully authenticated as <email>." ("Already authenticated as <email>." and "Logged in as
// <email>." are its other wordings). This line is the only place agy names the account: its status (session/new),
// `-p /usage` and `models` don't, and nothing here reads agy's sign-in to find out (terms checklist T1).
var signedInAsRe = regexp.MustCompile(`(?i)(?:authenticated as|logged in as)\s+"?([^\s"]+@[^\s"]+?)"?\.?(?:\s|$)`)

// signedInAs is the email agy's sign-in output says it signed in as, lower-case, or "" if it names none.
func signedInAs(out string) string {
	m := signedInAsRe.FindStringSubmatch(out)
	if m == nil {
		return ""
	}
	return driver.CleanEmail(strings.ToLower(m[1]))
}

// accountFile is the Link's own record of the Google account agy last said it signed in as in profile p. It sits in
// the profile's own folder, outside the HOME agy keeps its files in, and holds only that email.
func accountFile(p driver.Profile) string { return filepath.Join(p.Dir, "google-account") }

// recordAccount keeps email as the profile's Google account, or empties the record when email is "", so a sign-in
// that named no account never leaves an earlier one's email standing. The file is overwritten in place, never
// deleted: emptying it works even where the folder can't be written to, and a write cut short names no one.
func recordAccount(p driver.Profile, email string) {
	if email != "" {
		email += "\n"
	}
	_ = os.WriteFile(accountFile(p), []byte(email), 0o600)
}

// recordedAccount is the Google account the profile's last sign-in through the Link named, "" if unknown. It reads
// the Link's own record (accountFile) and no other file. Only a whole record counts: one ending in its newline.
func recordedAccount(p driver.Profile) string {
	b, err := os.ReadFile(accountFile(p))
	email, whole := strings.CutSuffix(string(b), "\n")
	if err != nil || !whole {
		return ""
	}
	return driver.CleanEmail(email)
}
