package antigravity

import (
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// passthrough is the allowlist of inherited environment variables. Everything else in the Link's environment is
// dropped: Google API keys and credentials (GEMINI_API_KEY, GOOGLE_API_KEY, GOOGLE_APPLICATION_CREDENTIALS, AGY_*),
// other providers' keys, the person's own HOME and XDG folders, and SSH_CONNECTION, so agy runs only on the
// sign-in in the profile and nothing tells it anything false about where it runs (terms checklist G2). The D-Bus
// session is left out too, and so is everything a sign-in would see differently from a turn: agy gets the same
// environment for its sign-in, its status and its turns, so it keeps and finds its sign-in in the same place.
var passthrough = map[string]bool{
	// Process basics.
	"PATH": true, "USER": true, "LOGNAME": true, "SHELL": true, "TMPDIR": true, "TZ": true, "LANG": true, "LANGUAGE": true,
	// Windows basics.
	"SYSTEMROOT": true, "SYSTEMDRIVE": true, "WINDIR": true, "COMSPEC": true, "PATHEXT": true, "TEMP": true,
	"TMP": true, "USERNAME": true, "PROGRAMDATA": true, "PROGRAMFILES": true, "PROGRAMFILES(X86)": true,
	// Corporate networks: a proxy and an extra CA bundle set by the person or IT. They can't change whose plan is used.
	"HTTPS_PROXY": true, "HTTP_PROXY": true, "NO_PROXY": true, "ALL_PROXY": true, "SSL_CERT_FILE": true, "SSL_CERT_DIR": true,
}

func allowed(key string) bool {
	if runtime.GOOS == "windows" {
		key = strings.ToUpper(key) // Windows variable names are case-insensitive.
	}
	switch key {
	case "http_proxy", "https_proxy", "no_proxy", "all_proxy":
		return true
	}
	return passthrough[key] || strings.HasPrefix(key, "LC_")
}

// Env builds agy's environment: allowlisted inherited variables, then HOME set to the profile's own home (on Windows
// also USERPROFILE and the AppData folders under it), so everything agy keeps belongs to the paired person alone.
func Env(inherited []string, home string) []string {
	env := map[string]string{}
	for _, kv := range inherited {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || !allowed(k) {
			continue
		}
		env[k] = v
	}
	env["HOME"] = home
	if runtime.GOOS == "windows" {
		env["USERPROFILE"] = home
		env["APPDATA"] = filepath.Join(home, "AppData", "Roaming")
		env["LOCALAPPDATA"] = filepath.Join(home, "AppData", "Local")
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}
