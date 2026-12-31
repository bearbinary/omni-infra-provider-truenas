package truenasrpc

import "regexp"

// likelySecretRe matches substrings that look like credentials an attacker
// could reuse: runs of 20 or more alphanumeric, dash or underscore characters.
// That covers TrueNAS API keys, which use the `N-<48+ chars>` format, and
// generic tokens.
var likelySecretRe = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9_\-]{19,}`)

// RedactLikelySecrets replaces secret-shaped substrings in a string with a
// redaction marker. Used to scrub server-supplied text before it is wrapped
// into errors or printed.
func RedactLikelySecrets(s string) string {
	return likelySecretRe.ReplaceAllString(s, "[REDACTED]")
}
