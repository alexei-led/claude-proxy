package relay

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strings"
)

const localKeyHeader = "X-Claude-Proxy-Key"

func localAccess(header http.Header, token string) bool {
	values := header.Values(localKeyHeader)
	return len(values) == 1 && sameSecret(values[0], token)
}

func sameSecret(a, b string) bool {
	supplied := sha256.Sum256([]byte(a))
	expected := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(supplied[:], expected[:]) == 1
}

func oauthAuthorization(header http.Header) (string, bool) {
	values := header.Values("Authorization")
	if len(values) != 1 {
		return "", false
	}
	scheme, value, ok := strings.Cut(values[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || value == "" || strings.ContainsAny(value, " \t\r\n,") {
		return "", false
	}
	return values[0], true
}

func outboundHeaders(in http.Header, route *upstream, oauth string) http.Header {
	var out http.Header
	if route.mode == authOAuth {
		out = in.Clone()
		stripCredentials(out)
		out.Del("X-Relay-Request-Id")
		// The usage reader parses plain bytes only. Without this header the
		// transport, which does not ask for compression, gets plain bytes.
		out.Del("Accept-Encoding")
		out.Set("Authorization", oauth)
	} else {
		out = make(http.Header)
		for _, key := range []string{"Content-Type", "Accept", "Anthropic-Version", "Anthropic-Beta", "User-Agent"} {
			if values, ok := in[key]; ok {
				out[key] = append([]string(nil), values...)
			}
		}
		switch route.mode {
		case authBearer:
			out.Set("Authorization", "Bearer "+route.key)
		case authAPIKey:
			out.Set("X-Api-Key", route.key)
		}
	}
	return out
}

func stripCredentials(header http.Header) {
	for _, key := range []string{localKeyHeader, "Authorization", "Proxy-Authorization", "X-Api-Key", "Cookie", "Set-Cookie"} {
		header.Del(key)
	}
}
