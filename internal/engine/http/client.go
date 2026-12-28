package httpengine

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/net/publicsuffix"
)

func NewHTTPClient(proxyURL string) *http.Client {
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   20 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   64,
		MaxConnsPerHost:       64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS12,
		},
	}

	if strings.TrimSpace(proxyURL) != "" {
		if parsed, err := url.Parse(strings.TrimSpace(proxyURL)); err == nil {
			transport.Proxy = http.ProxyURL(parsed)
		}
	} else {
		transport.Proxy = http.ProxyFromEnvironment
	}

	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 15 {
				return http.ErrUseLastResponse
			}
			if len(via) > 0 {
				orig := via[0]
				prev := via[len(via)-1]

				downgraded := (strings.EqualFold(orig.URL.Scheme, "https") || strings.EqualFold(prev.URL.Scheme, "https")) &&
					!strings.EqualFold(req.URL.Scheme, "https")

				// Preserve User-Agent across redirects
				if ua := orig.Header.Get("User-Agent"); ua != "" && req.Header.Get("User-Agent") == "" {
					req.Header.Set("User-Agent", ua)
				}

				// Preserve Referer unless downgrading HTTPS -> HTTP
				if downgraded {
					req.Header.Del("Referer")
				} else if ref := orig.Header.Get("Referer"); ref != "" && req.Header.Get("Referer") == "" {
					req.Header.Set("Referer", ref)
				}

				// Authorization is strictly limited to exact same origin without downgrade
				if downgraded || !SameOrigin(orig.URL, req.URL) {
					req.Header.Del("Authorization")
					req.Header.Del("Proxy-Authorization")
				} else if auth := orig.Header.Get("Authorization"); auth != "" && req.Header.Get("Authorization") == "" {
					req.Header.Set("Authorization", auth)
				}

				// Cookie forwarding: block HTTPS->HTTP downgrade, block public suffixes,
				// and allow only same host or legitimate parent domain within the same eTLD+1.
				if downgraded || !CanForwardCookie(orig.URL, req.URL) {
					req.Header.Del("Cookie")
				} else if ck := orig.Header.Get("Cookie"); ck != "" && req.Header.Get("Cookie") == "" {
					req.Header.Set("Cookie", ck)
				}
			}
			return nil
		},
	}
}

func normHost(u *url.URL) string {
	if u == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
}

func effectivePort(u *url.URL) string {
	if u == nil {
		return ""
	}
	if p := u.Port(); p != "" {
		return p
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}

func portsCompatible(src, dst *url.URL) bool {
	if strings.EqualFold(src.Scheme, dst.Scheme) {
		return effectivePort(src) == effectivePort(dst)
	}
	// Allow standard HTTP (80) -> HTTPS (443) upgrade on same host/parent domain
	if strings.EqualFold(src.Scheme, "http") && strings.EqualFold(dst.Scheme, "https") {
		srcPort := effectivePort(src)
		dstPort := effectivePort(dst)
		return srcPort == "80" && dstPort == "443"
	}
	return false
}

// SameOrigin returns true iff two HTTP(S) URLs share scheme, normalized host, and effective port.
func SameOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	sa := strings.ToLower(a.Scheme)
	sb := strings.ToLower(b.Scheme)
	if (sa != "http" && sa != "https") || sa != sb {
		return false
	}
	ha := normHost(a)
	hb := normHost(b)
	return ha != "" && ha == hb && effectivePort(a) == effectivePort(b)
}

// CanForwardCookie reports whether a Cookie originally targeted at src may safely
// be forwarded to dst during a redirect. It rejects HTTPS->HTTP downgrades, public
// suffix targets (e.g. co.uk, github.io), IP cross-host/port hops, and parent->subdomain leaks.
func CanForwardCookie(src, dst *url.URL) bool {
	if src == nil || dst == nil {
		return false
	}
	sScheme := strings.ToLower(src.Scheme)
	dScheme := strings.ToLower(dst.Scheme)
	if (sScheme != "http" && sScheme != "https") || (dScheme != "http" && dScheme != "https") {
		return false
	}
	// Never downgrade HTTPS -> HTTP
	if sScheme == "https" && dScheme != "https" {
		return false
	}
	if !portsCompatible(src, dst) {
		return false
	}

	sHost := normHost(src)
	dHost := normHost(dst)
	if sHost == "" || dHost == "" {
		return false
	}
	if sHost == dHost {
		return true
	}

	// Never perform domain-suffix matching on literal IP addresses or localhost
	if net.ParseIP(sHost) != nil || net.ParseIP(dHost) != nil {
		return false
	}
	if sHost == "localhost" || dHost == "localhost" {
		return false
	}

	// Allow forwarding from a subdomain to its legitimate parent domain only when
	// dst is NOT a public suffix and both share the exact same registered eTLD+1.
	if !strings.HasSuffix(sHost, "."+dHost) {
		return false
	}
	sReg, err1 := publicsuffix.EffectiveTLDPlusOne(sHost)
	dReg, err2 := publicsuffix.EffectiveTLDPlusOne(dHost)
	if err1 != nil || err2 != nil || sReg == "" || dReg == "" {
		return false
	}
	return strings.EqualFold(sReg, dReg)
}

// ScopeHeadersForSubRequest filters headers when a sub-resource request (such as an HLS
// variant playlist, key URI, init map, or media segment) targets targetURL from originURL.
// Same-origin requests retain all headers; cross-origin or scheme-downgraded requests retain
// only User-Agent and (if not downgraded from HTTPS to HTTP) Referer.
func ScopeHeadersForSubRequest(originURL, targetURL *url.URL, headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	if SameOrigin(originURL, targetURL) {
		out := make(map[string]string, len(headers))
		for k, v := range headers {
			out[k] = v
		}
		return out
	}

	downgraded := originURL != nil && targetURL != nil &&
		strings.EqualFold(originURL.Scheme, "https") && !strings.EqualFold(targetURL.Scheme, "https")

	out := make(map[string]string)
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "user-agent" {
			out[k] = v
		} else if lk == "referer" && !downgraded {
			out[k] = v
		}
	}
	return out
}

// ScopeHeadersForRedirect filters headers when following up a request on finalRaw
// that was reached by redirecting from origRaw.
func ScopeHeadersForRedirect(origRaw, finalRaw string, headers map[string]string) map[string]string {
	if len(headers) == 0 || origRaw == "" || finalRaw == "" || origRaw == finalRaw {
		return headers
	}
	origURL, err1 := url.Parse(origRaw)
	finalURL, err2 := url.Parse(finalRaw)
	if err1 != nil || err2 != nil {
		return headers
	}
	if SameOrigin(origURL, finalURL) {
		return headers
	}
	downgraded := strings.EqualFold(origURL.Scheme, "https") && !strings.EqualFold(finalURL.Scheme, "https")
	allowCookie := !downgraded && CanForwardCookie(origURL, finalURL)

	out := make(map[string]string, len(headers))
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "authorization", "proxy-authorization":
			continue
		case "cookie":
			if allowCookie {
				out[k] = v
			}
		case "referer":
			if !downgraded {
				out[k] = v
			}
		default:
			out[k] = v
		}
	}
	return out
}

func ApplyHeaders(req *http.Request, headers map[string]string, defaultUA string) {
	hasUA := false
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" || v == "" {
			continue
		}
		// Never override Range or Host headers blindly
		if lk == "range" || lk == "host" || lk == "content-length" || lk == "accept-encoding" {
			continue
		}
		if lk == "user-agent" {
			hasUA = true
		}
		req.Header.Set(k, v)
	}
	if !hasUA && defaultUA != "" {
		req.Header.Set("User-Agent", defaultUA)
	}
	// Disable transparent gzip compression so Content-Length / byte offsets stay exact
	req.Header.Set("Accept-Encoding", "identity")
}
