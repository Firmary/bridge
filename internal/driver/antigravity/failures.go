package antigravity

import (
	"regexp"

	"github.com/Firmary/bridge/internal/protocol"
)

// patterns are checked in order against agy's error text. Each has a name that is safe to log and to send to Firmary;
// the matched text is never kept. A suspension comes first: Firmary must tell the person and point them to Google's
// appeal, never retry it or try another account (terms checklist T8). The rest are as agy 1.5.x words them
// ("Authentication required", "You have exhausted your capacity on this model", RESOURCE_EXHAUSTED).
var patterns = []struct {
	class, name string
	re          *regexp.Regexp
}{
	{protocol.ClassAuth, "account_suspended", regexp.MustCompile(`(?i)account (has been |was |is )?(suspended|disabled|restricted|blocked)|access (has been |was |is )?suspended|disabled in this account|(terms of service|tos) violation|violation of (the )?(terms of service|tos)`)},
	{protocol.ClassAuth, "not_logged_in", regexp.MustCompile(`(?i)authentication required|not (logged|signed) in|unauthenticated|please (log|sign) ?in|--login|invalid_grant|reauth`)},
	{protocol.ClassAuth, "unauthorized", regexp.MustCompile(`(?i)unauthori[sz]ed|\b401\b|\b403\b|forbidden|permission denied`)},
	{protocol.ClassRateLimit, "usage_limit", regexp.MustCompile(`(?i)exhausted your capacity|quota will reset|usage limit|limit reached|out of credits`)},
	{protocol.ClassRateLimit, "rate_limit", regexp.MustCompile(`(?i)resource.?(has been )?exhausted|rate.?limit|\b429\b|too many requests`)},
	{protocol.ClassPolicy, "model_not_available", regexp.MustCompile(`(?i)not among the models|model.*(not supported|not found|does not exist|not available)|unknown model|invalid model`)},
	{protocol.ClassPolicy, "context_too_long", regexp.MustCompile(`(?i)context (window|length)|prompt is too long|input token count`)},
	{protocol.ClassTransient, "overloaded", regexp.MustCompile(`(?i)no capacity|overloaded|\b503\b|\b529\b|unavailable`)},
	{protocol.ClassTransient, "transient", regexp.MustCompile(`(?i)\b5\d\d\b|connection (reset|refused|failed)|timed? ?out|network|deadline exceeded`)},
}

// Classify returns an error class and pattern name for agy's error text. Unmatched text is fatal/unclassified.
func Classify(text string) (class, pattern string) {
	for _, p := range patterns {
		if p.re.MatchString(text) {
			return p.class, p.name
		}
	}
	return protocol.ClassFatal, "unclassified"
}
