package httpengine

import (
	"crypto/tls"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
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
				prev := via[0]
				// Preserve User-Agent and Referer across redirects
				if ua := prev.Header.Get("User-Agent"); ua != "" && req.Header.Get("User-Agent") == "" {
					req.Header.Set("User-Agent", ua)
				}
				if ref := prev.Header.Get("Referer"); ref != "" && req.Header.Get("Referer") == "" {
					req.Header.Set("Referer", ref)
				}
				// Preserve Cookie on same host or parent-domain redirect
				if ck := prev.Header.Get("Cookie"); ck != "" && req.Header.Get("Cookie") == "" {
					if sameDomainOrSubdomain(prev.URL.Hostname(), req.URL.Hostname()) {
						req.Header.Set("Cookie", ck)
					}
				}
			}
			return nil
		},
	}
}

func sameDomainOrSubdomain(a, b string) bool {
	a = strings.ToLower(strings.TrimSpace(a))
	b = strings.ToLower(strings.TrimSpace(b))
	if a == b {
		return true
	}
	if strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a) {
		return true
	}
	return false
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
