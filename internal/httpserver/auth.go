package httpserver

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

// requireBearerToken wraps next so only requests carrying
// "Authorization: Bearer <token>" matching token are allowed through — this
// is exactly the shape Miranda's own mcp.servers[].token_env config expects
// on the client side. Comparison uses subtle.ConstantTimeCompare so a
// wrong-but-close guess can't be distinguished from a wrong one by timing.
//
// An empty token always fails closed (500, never 200), even against an
// empty presented value: subtle.ConstantTimeCompare treats two empty slices
// as equal, so without this guard an unset/misconfigured auth token would
// silently accept any request carrying "Authorization: Bearer " with
// nothing after it.
func requireBearerToken(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" {
			http.Error(w, "server misconfigured: no auth token configured", http.StatusInternalServerError)
			return
		}

		const prefix = "Bearer "
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, prefix) {
			http.Error(w, "missing or malformed Authorization header", http.StatusUnauthorized)
			return
		}

		presented := strings.TrimPrefix(auth, prefix)
		if subtle.ConstantTimeCompare([]byte(presented), []byte(token)) != 1 {
			http.Error(w, "invalid token", http.StatusUnauthorized)
			return
		}

		next.ServeHTTP(w, r)
	})
}
