// Package httpx holds the JSON response helpers every handler shares.
package httpx

import (
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
)

func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func WriteError(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, map[string]string{"error": msg})
}

// WriteErrorCode is WriteError with a machine-readable code, for answers a
// client must tell apart from the plain status.
func WriteErrorCode(w http.ResponseWriter, status int, msg, code string) {
	WriteJSON(w, status, map[string]string{"error": msg, "code": code})
}

// ClientIP is the address the request came from, without the port. Behind
// nginx it is the real client: the server's RealIP middleware has already
// replaced RemoteAddr with the X-Real-IP that nginx set. Empty when unknown.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.String()
	}
	return ""
}
