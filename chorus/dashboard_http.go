// This file applies dashboard HTTP and loopback request rules.
package chorus

import (
	"context"
	"net"
	"net/http"
	"strings"
)

type (
	// localTerminalViewKey marks a view request from and to a loopback socket.
	localTerminalViewKey struct{}
)

// LocalOnly returns middleware that rejects requests a DNS-rebinding page or
// another website could send, answering them with 403 Forbidden. The Host
// header must name a loopback address (localhost, 127.0.0.1, or ::1), because a
// rebound attacker page sends its own hostname as Host. When an Origin header
// is present it must be one of origins, which the composition root seeds with
// the server's own loopback origins. Requests without Origin (curl, tests) pass
// once Host is loopback. A browser request whose Sec-Fetch-Site says another
// site started it is rejected even without Origin, which covers <script src>
// loads. NewHTTPHandler wraps the dashboard's view API with it, and the chorus
// command wraps its own dashboard routes (such as /update) with the same rule.
func LocalOnly(origins ...string) func(http.Handler) http.Handler {
	allowed := make(map[string]struct{}, len(origins))
	for _, o := range origins {
		allowed[o] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !IsLoopbackHost(r.Host) || !viewOriginAllowed(r, allowed) || !sameSiteFetch(r) {
				http.Error(w, "forbidden: request must be addressed to this machine", http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// localDashboardPeer checks the TCP peer so a remote caller cannot pose as a
// local participant by sending a loopback Host header.
func localDashboardPeer(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !dashboardLoopbackPeer(r) {
			http.Error(w, "forbidden: request must come from this machine", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// dashboardLoopbackPeer checks the TCP peer instead of client-supplied headers.
func dashboardLoopbackPeer(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	return err == nil && net.ParseIP(host).IsLoopback()
}

// localDashboardView protects the viewer's private projection and prevents
// caches from serving one viewer's response to another request.
func localDashboardView(next http.Handler) http.Handler {
	local := localDashboardPeer(next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Chorus-Viewer")
		if dashboardLoopbackPeer(r) && localTerminalRequest(r.Context()) {
			r = r.WithContext(context.WithValue(r.Context(), localTerminalViewKey{}, true))
		}
		if r.Header.Get("Chorus-Viewer") != "" {
			w.Header().Set("Cache-Control", "private, no-store")
			local.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// IsLoopbackHost reports whether hostport (an HTTP Host header value, with or
// without a port) names localhost or a loopback IP address. The dashboard and
// its view API answer only requests addressed to such a host; the chorus CLI
// uses the same rule to decide whether it can print or open a dashboard URL.
func IsLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// sameSiteFetch reports whether a browser marked r as coming from the page's
// own origin or from the user directly. Browsers send Sec-Fetch-Site on every
// request, including <script src> loads that carry no Origin header; requests
// from non-browser clients omit it and are allowed.
func sameSiteFetch(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	default:
		return false
	}
}

// viewOriginAllowed reports whether r carries no Origin header, or exactly
// one whose value is in allowed.
func viewOriginAllowed(r *http.Request, allowed map[string]struct{}) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) > 1 {
		return false
	}
	_, ok := allowed[origins[0]]
	return ok
}

// localAgentLauncher rejects servers and peers that do not both use loopback.
// A browser may change launcher state only from this dashboard's own origin:
// a site allowed with -origins can read the dashboard but cannot start or
// show agents. A request without an Origin, from a local process, passes.
func localAgentLauncher(next http.Handler) http.Handler {
	return localDashboardPeer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		if !localTerminalRequest(r.Context()) {
			http.Error(w, "forbidden: Add agent requires a loopback listener", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); r.Method != http.MethodGet && origin != "" && origin != "http://"+r.Host {
			http.Error(w, "forbidden: Add agent accepts changes only from this dashboard", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	}))
}
