package truenasrpc

import (
	"fmt"
	"regexp"
	"strings"
)

// UndecodableLogin describes an auth.login_ex answer that could not be read.
const UndecodableLogin = "TrueNAS rejected the login (undecodable response): the provider cannot read the answer to auth.login_ex, check that TRUENAS_HOST points at a supported TrueNAS version"

var loginGuidance = map[string]string{
	"AUTH_ERR":     "unknown account or wrong credentials, check TRUENAS_API_USERNAME and TRUENAS_API_KEY",
	"EXPIRED":      "the API key has expired, create a new key and set TRUENAS_API_KEY",
	"DENIED":       "the credential lacks API access, grant the credential API access on TrueNAS",
	"OTP_REQUIRED": "the account requires 2FA, the provider does not support 2FA logins",
	"REDIRECT":     "this node does not accept logins, point TRUENAS_HOST at the active node",
}

var responseTypeRe = regexp.MustCompile(`^[A-Z_]{1,64}$`)

// LoginRefusal describes an auth.login_ex answer that did not accept the login.
// It is safe to log: server-supplied text is redacted or left out.
func LoginRefusal(responseType string, urls []string) string {
	guidance, known := loginGuidance[responseType]
	if !known {
		guidance = "the provider does not know this response type, check the account and API key settings on TrueNAS"
	}

	if responseType == "REDIRECT" && len(urls) > 0 {
		guidance += ": " + RedactLikelySecrets(strings.Join(urls, ", "))
	}

	if !responseTypeRe.MatchString(responseType) {
		responseType = "unrecognized"
	}

	return fmt.Sprintf("TrueNAS rejected the login (%s): %s", responseType, guidance)
}

// LoginRPCError describes an RPC error returned to a login. The reason is
// redacted because TrueNAS middleware has historically echoed request params,
// which can hold the API key, back in error reasons.
func LoginRPCError(code int, reason string) string {
	return fmt.Sprintf("TrueNAS rejected the login (error %d): %s, check the account and API key settings on TrueNAS",
		code, RedactLikelySecrets(reason))
}
