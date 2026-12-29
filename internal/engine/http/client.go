package httpengine

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/publicsuffix"

	"velodown/internal/util"
)

var (
	// ErrBlockedTarget indicates a deterministic security/SSRF/scheme/proxy policy rejection.
	ErrBlockedTarget = errors.New("blocked target")
	// ErrRedirectLoop indicates an HTTP redirect chain exceeded the maximum allowed hops.
	ErrRedirectLoop = errors.New("stopped after 15 redirects")
)

// IsNonRetryableNetError reports whether an error from client.Do is deterministic
// (SSRF/policy block, redirect loop, invalid proxy, TLS certificate error, unsupported scheme)
// and therefore should fail fast rather than burning retry backoff cycles.
func IsNonRetryableNetError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrBlockedTarget) || errors.Is(err, ErrRedirectLoop) || errors.Is(err, context.Canceled) {
		return true
	}
	var certInvalid x509.CertificateInvalidError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	if errors.As(err, &certInvalid) || errors.As(err, &unknownAuth) || errors.As(err, &hostErr) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "stopped after 15 redirects") ||
		strings.Contains(msg, "unsupported protocol scheme") ||
		strings.Contains(msg, "invalid proxy URL")
}

// isSafeCrossOriginHeader defines the strict header allowlist permitted across origin
// boundaries (excluding Cookie and Referer, which are governed separately).
func isSafeCrossOriginHeader(lowerKey string) bool {
	switch lowerKey {
	case "user-agent", "accept", "accept-language", "accept-encoding",
		"range", "if-range", "if-modified-since", "if-none-match":
		return true
	default:
		return false
	}
}

// OriginOnlyReferer reduces an HTTP(S) Referer URL to "scheme://host/" (strict-origin-when-cross-origin),
// stripping paths, query tokens, fragments, and userinfo.
func OriginOnlyReferer(rawRef string) string {
	u, err := url.Parse(strings.TrimSpace(rawRef))
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return scheme + "://" + u.Host + "/"
}

const (
	RedirectTaintNone      = 0 // untainted same-origin redirect chain
	RedirectTaintOrigin    = 1 // left origin, stayed within cookie scope, no HTTPS -> HTTP downgrade
	RedirectTaintCookie    = 2 // left cookie scope, no HTTPS -> HTTP downgrade
	RedirectTaintDowngrade = 3 // ever downgraded HTTPS -> HTTP
)

// InspectResponseRedirectTaint inspects the full redirect chain attached to an *http.Response
// and reports whether ANY intermediate hop left the initial origin, left cookie scope, or downgraded HTTPS -> HTTP (R14-06).
func InspectResponseRedirectTaint(resp *http.Response) (everLeftOrigin bool, everLeftCookieScope bool, everDowngraded bool) {
	if resp == nil || resp.Request == nil {
		return false, false, false
	}
	var rev []*http.Request
	cur := resp.Request
	for cur != nil && len(rev) < 16 {
		rev = append(rev, cur)
		if cur.Response == nil {
			cur = nil
			break
		}
		cur = cur.Response.Request
	}
	if cur != nil {
		// Fail closed if redirect chain exceeds 16 hops and Hop 0 was truncated.
		return true, true, true
	}
	if len(rev) <= 1 {
		return false, false, false
	}
	origURL := rev[len(rev)-1].URL
	if origURL == nil {
		return true, true, true
	}
	sawHTTPS := strings.EqualFold(origURL.Scheme, "https")
	for i := len(rev) - 2; i >= 0; i-- {
		hopURL := rev[i].URL
		if hopURL == nil {
			return true, true, true
		}
		if sawHTTPS && !strings.EqualFold(hopURL.Scheme, "https") {
			everDowngraded = true
		}
		if strings.EqualFold(hopURL.Scheme, "https") {
			sawHTTPS = true
		}
		if !SameOrigin(origURL, hopURL) {
			everLeftOrigin = true
		}
		if !CanForwardCookie(origURL, hopURL) {
			everLeftCookieScope = true
		}
	}
	return everLeftOrigin, everLeftCookieScope, everDowngraded
}

// ResponseRedirectTaintLevel converts InspectResponseRedirectTaint into the monotonic 0..3 taint lattice.
func ResponseRedirectTaintLevel(resp *http.Response) int {
	lOrig, lCook, down := InspectResponseRedirectTaint(resp)
	if down {
		return RedirectTaintDowngrade
	}
	if lCook {
		return RedirectTaintCookie
	}
	if lOrig {
		return RedirectTaintOrigin
	}
	return RedirectTaintNone
}

// EffectiveTaintLevel normalizes (RedirectTainted, RedirectTaintLevel) pairs, treating legacy
// RedirectTainted=true with level=0 conservatively as RedirectTaintCookie.
func EffectiveTaintLevel(tainted bool, level int) int {
	if level > 0 {
		return level
	}
	if tainted {
		return RedirectTaintCookie
	}
	return RedirectTaintNone
}

// StripCredentialsForTaintedChain returns only non-sensitive allowlisted headers after a tainted
// multi-hop redirect chain (retaining Referer only when no HTTPS -> HTTP downgrade occurred).
func StripCredentialsForTaintedChain(headers map[string]string, downgraded bool) map[string]string {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]string)
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "user-agent" || lk == "accept" || lk == "accept-language" {
			out[k] = v
		} else if lk == "referer" && !downgraded {
			out[k] = v
		}
	}
	return out
}

// ApplyRedirectHeaderPolicy enforces taint-aware credential isolation across the ENTIRE redirect chain:
// - If ANY hop in via -> req downgrades HTTPS -> HTTP, Cookie, Referer, and all non-allowlisted headers are stripped permanently.
// - If ANY hop leaves orig's origin, all custom/sensitive headers (outside a strict safe allowlist) are stripped and NEVER restored on a bounce back.
// - Cookie is forwarded ONLY if every hop stayed within CanForwardCookie(orig, hop) without downgrade.
func ApplyRedirectHeaderPolicy(req *http.Request, via []*http.Request) {
	if len(via) == 0 {
		return
	}
	orig := via[0]

	everDowngraded := false
	everLeftOrigin := false
	everLeftCookieScope := false

	sawHTTPS := strings.EqualFold(orig.URL.Scheme, "https")
	for i := 1; i < len(via); i++ {
		hop := via[i]
		if sawHTTPS && !strings.EqualFold(hop.URL.Scheme, "https") {
			everDowngraded = true
		}
		if strings.EqualFold(hop.URL.Scheme, "https") {
			sawHTTPS = true
		}
		if !SameOrigin(orig.URL, hop.URL) {
			everLeftOrigin = true
		}
		if !CanForwardCookie(orig.URL, hop.URL) {
			everLeftCookieScope = true
		}
	}
	if sawHTTPS && !strings.EqualFold(req.URL.Scheme, "https") {
		everDowngraded = true
	}
	if !SameOrigin(orig.URL, req.URL) {
		everLeftOrigin = true
	}
	if !CanForwardCookie(orig.URL, req.URL) {
		everLeftCookieScope = true
	}

	sameOrig := !everDowngraded && !everLeftOrigin
	allowCookie := !everDowngraded && !everLeftCookieScope

	// Always preserve User-Agent across redirects
	if ua := orig.Header.Get("User-Agent"); ua != "" && req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", ua)
	}

	// Preserve Referer unless ANY hop downgraded HTTPS -> HTTP; for Go stdlib auto-synthesized
	// Referer (when orig had no explicit Referer), enforce strict-origin-when-cross-origin so
	// presigned query tokens and private paths never leak cross-origin (R14-22).
	if everDowngraded {
		req.Header.Del("Referer")
	} else if origRef := orig.Header.Get("Referer"); origRef != "" {
		if req.Header.Get("Referer") == "" {
			req.Header.Set("Referer", origRef)
		}
	} else if !sameOrig {
		if autoRef := req.Header.Get("Referer"); autoRef != "" {
			if trimmedRef := OriginOnlyReferer(autoRef); trimmedRef != "" {
				req.Header.Set("Referer", trimmedRef)
			} else {
				req.Header.Del("Referer")
			}
		}
	}

	if !sameOrig {
		// Strict allowlist on any cross-origin or tainted redirect chain prevents custom auth
		// headers (X-Access-Token, X-Session-Id, Private-Token, Origin, etc.) from leaking.
		for k := range req.Header {
			lk := strings.ToLower(strings.TrimSpace(k))
			if isSafeCrossOriginHeader(lk) {
				continue
			}
			if lk == "cookie" && allowCookie {
				continue
			}
			if lk == "referer" && !everDowngraded {
				continue
			}
			req.Header.Del(k)
		}
	}

	// Restore allowed headers from orig ONLY when the entire chain remained untainted.
	if allowCookie {
		if ck := orig.Header.Get("Cookie"); ck != "" && req.Header.Get("Cookie") == "" {
			req.Header.Set("Cookie", ck)
		}
	}
	if sameOrig {
		for k, vals := range orig.Header {
			lk := strings.ToLower(strings.TrimSpace(k))
			if lk == "cookie" || lk == "referer" || lk == "user-agent" || lk == "host" || lk == "content-length" || lk == "range" || lk == "if-range" {
				continue
			}
			if len(vals) > 0 && req.Header.Get(k) == "" {
				req.Header[k] = append([]string(nil), vals...)
			}
		}
	}
}

// isNumericIPv4CandidateLabel reports whether a hostname label looks like a numeric IPv4 part
// (all ASCII digits or 0x/0X hex prefix). Per WHATWG URL §3.5 / RFC 1123, DNS TLDs are never
// purely numeric, so only hosts whose FINAL label is numeric are parsed as IPv4 candidates.
func isNumericIPv4CandidateLabel(p string) bool {
	if p == "" {
		return false
	}
	if strings.HasPrefix(p, "0x") || strings.HasPrefix(p, "0X") {
		if len(p) == 2 {
			return true
		}
		for i := 2; i < len(p); i++ {
			c := p[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	return true
}

// parseNonCanonicalIPv4 detects WHATWG / POSIX / Windows inet_aton IPv4 host representations
// such as "127.1", "127.0.1", "0", "2130706433", "2852039166", "0x7f000001", "0177.0.0.1",
// and "169.254.43518" that netip.ParseAddr rejects but proxies/OS resolvers accept.
func parseNonCanonicalIPv4(h string) (addr netip.Addr, isIP bool, malformed bool) {
	if h == "" {
		return netip.Addr{}, false, false
	}
	parts := strings.Split(h, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return netip.Addr{}, false, false
	}
	// Check the trailing TLD label FIRST so legitimate domains like 08.cdn.example.com or 0x.org
	// are immediately classified as normal DNS hostnames rather than malformed IPv4 literals.
	if !isNumericIPv4CandidateLabel(parts[len(parts)-1]) {
		return netip.Addr{}, false, false
	}
	nums := make([]uint64, len(parts))
	for i, p := range parts {
		if p == "" {
			return netip.Addr{}, false, false
		}
		if strings.HasPrefix(p, "0x") || strings.HasPrefix(p, "0X") {
			if len(p) == 2 {
				return netip.Addr{}, false, true
			}
			v, err := strconv.ParseUint(p[2:], 16, 64)
			if err != nil {
				return netip.Addr{}, false, true
			}
			nums[i] = v
			continue
		}
		// Must be strictly ASCII digits to qualify as decimal/octal numeric IPv4 label
		allDigits := true
		for j := 0; j < len(p); j++ {
			if p[j] < '0' || p[j] > '9' {
				allDigits = false
				break
			}
		}
		if !allDigits {
			return netip.Addr{}, false, false
		}
		if len(p) > 1 && p[0] == '0' {
			v, err := strconv.ParseUint(p, 8, 64)
			if err != nil {
				// Numeric label starting with '0' containing '8'/'9' (e.g. 0177.0.0.9) -> treat as malformed IP
				return netip.Addr{}, false, true
			}
			nums[i] = v
			continue
		}
		v, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return netip.Addr{}, false, true
		}
		nums[i] = v
	}

	var ip32 uint64
	switch len(nums) {
	case 1:
		if nums[0] > 0xffffffff {
			return netip.Addr{}, false, true
		}
		ip32 = nums[0]
	case 2:
		if nums[0] > 0xff || nums[1] > 0xffffff {
			return netip.Addr{}, false, true
		}
		ip32 = (nums[0] << 24) | nums[1]
	case 3:
		if nums[0] > 0xff || nums[1] > 0xff || nums[2] > 0xffff {
			return netip.Addr{}, false, true
		}
		ip32 = (nums[0] << 24) | (nums[1] << 16) | nums[2]
	case 4:
		if nums[0] > 0xff || nums[1] > 0xff || nums[2] > 0xff || nums[3] > 0xff {
			return netip.Addr{}, false, true
		}
		ip32 = (nums[0] << 24) | (nums[1] << 16) | (nums[2] << 8) | nums[3]
	}

	b := [4]byte{
		byte(ip32 >> 24),
		byte(ip32 >> 16),
		byte(ip32 >> 8),
		byte(ip32),
	}
	return netip.AddrFrom4(b), true, false
}

// ParseHostAddr parses both canonical IPv4/IPv6 literals (with or without surrounding brackets)
// and non-canonical inet_aton IPv4 forms, rejecting RFC 6874 %zone identifiers before ParseAddr.
func ParseHostAddr(rawHost string) (addr netip.Addr, isIP bool, malformed bool) {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if h == "" {
		return netip.Addr{}, false, false
	}
	// Reject RFC 6874 zoned IPv6 BEFORE netip.ParseAddr (Go's IsUnspecified compares Zone too!).
	if strings.Contains(h, "%") {
		return netip.Addr{}, false, true
	}
	if parsed, err := netip.ParseAddr(h); err == nil {
		if parsed.Zone() != "" {
			return netip.Addr{}, false, true
		}
		return parsed.Unmap(), true, false
	}
	return parseNonCanonicalIPv4(h)
}

func parseHostAddr(rawHost string) (addr netip.Addr, isIP bool, malformed bool) {
	return ParseHostAddr(rawHost)
}

// IsLoopbackHost reports whether host is localhost, *.localhost, or any canonical/non-canonical loopback IP.
func IsLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		h = h[1 : len(h)-1]
	}
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	if addr, isIP, _ := ParseHostAddr(h); isIP {
		if addr.IsLoopback() {
			return true
		}
		if emb, ok := embeddedIPv4(addr); ok && emb.IsLoopback() {
			return true
		}
	}
	return false
}

func isLoopbackHost(host string) bool {
	return IsLoopbackHost(host)
}

// embeddedIPv4 extracts IPv4 addresses embedded inside RFC 6052 NAT64 well-known prefix (64:ff9b::/96),
// RFC 8215 local-use NAT64 (64:ff9b:1::/48), SIIT IPv4-translated (::ffff:0:0/96),
// RFC 3056 6to4 (2002::/16), or deprecated IPv4-compatible IPv6 addresses (::/96, excluding :: and ::1) (R14-09).
func embeddedIPv4(addr netip.Addr) (netip.Addr, bool) {
	if !addr.Is6() || addr.Is4In6() {
		return netip.Addr{}, false
	}
	b := addr.As16()
	// ::/96 (excluding :: and ::1)
	allZeroPrefix := true
	for i := 0; i < 12; i++ {
		if b[i] != 0 {
			allZeroPrefix = false
			break
		}
	}
	if allZeroPrefix && !(b[12] == 0 && b[13] == 0 && b[14] == 0 && (b[15] == 0 || b[15] == 1)) {
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
	}
	// ::ffff:0:0/96 (SIIT IPv4-translated IPv6)
	if b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 0 &&
		b[4] == 0 && b[5] == 0 && b[6] == 0 && b[7] == 0 &&
		b[8] == 0xff && b[9] == 0xff && b[10] == 0 && b[11] == 0 {
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
	}
	// 64:ff9b::/96 (RFC 6052 NAT64 well-known prefix)
	if b[0] == 0x00 && b[1] == 0x64 && b[2] == 0xff && b[3] == 0x9b &&
		b[4] == 0 && b[5] == 0 && b[6] == 0 && b[7] == 0 &&
		b[8] == 0 && b[9] == 0 && b[10] == 0 && b[11] == 0 {
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
	}
	// 64:ff9b:1::/48 (RFC 8215 Local-Use NAT64 prefix: supports both /96 tail and RFC 6052 /48 layout)
	if b[0] == 0x00 && b[1] == 0x64 && b[2] == 0xff && b[3] == 0x9b &&
		b[4] == 0x00 && b[5] == 0x01 {
		if b[12] != 0 || b[13] != 0 || b[14] != 0 || b[15] != 0 {
			return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}), true
		}
		return netip.AddrFrom4([4]byte{b[6], b[7], b[9], b[10]}), true
	}
	// 2002::/16 (RFC 3056 6to4 prefix)
	if b[0] == 0x20 && b[1] == 0x02 {
		return netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}), true
	}
	return netip.Addr{}, false
}

// CheckRestrictedIP validates a parsed IP address against "this network" (0.0.0.0/8), unspecified,
// link-local, all multicast (224.0.0.0/4 & ff00::/8), broadcast (255.255.255.255), zoned IPv6,
// NAT64/SIIT/6to4/IPv4-compatible embedded ranges, and (when !allowLoopback) loopback ranges (R14-09).
func CheckRestrictedIP(addr netip.Addr, allowLoopback bool) error {
	if addr.Zone() != "" {
		return fmt.Errorf("%w: zoned IP %s", ErrBlockedTarget, addr.String())
	}
	unmapped := addr.Unmap().WithZone("")
	if !unmapped.IsValid() {
		return fmt.Errorf("%w: invalid IP", ErrBlockedTarget)
	}
	if unmapped.IsUnspecified() || unmapped.IsLinkLocalUnicast() || unmapped.IsMulticast() {
		return fmt.Errorf("%w: restricted IP %s", ErrBlockedTarget, unmapped.String())
	}
	if unmapped.Is4() {
		v4 := unmapped.As4()
		if v4[0] == 0 || v4 == [4]byte{255, 255, 255, 255} {
			return fmt.Errorf("%w: restricted IPv4 %s", ErrBlockedTarget, unmapped.String())
		}
	}
	if unmapped.IsLoopback() && !allowLoopback {
		return fmt.Errorf("%w: loopback IP %s", ErrBlockedTarget, unmapped.String())
	}
	if emb, ok := embeddedIPv4(unmapped); ok {
		if err := CheckRestrictedIP(emb, allowLoopback); err != nil {
			return err
		}
	}
	return nil
}

func checkRestrictedIP(addr netip.Addr, allowLoopback bool) error {
	return CheckRestrictedIP(addr, allowLoopback)
}

func validateRedirectAddr(addr netip.Addr, target *url.URL, origIsLoopback bool) error {
	if err := checkRestrictedIP(addr, origIsLoopback); err != nil {
		targetStr := ""
		if target != nil {
			targetStr = target.String()
		}
		return &url.Error{Op: "redirect", URL: targetStr, Err: err}
	}
	return nil
}

// ValidateDialTarget validates a raw host or host:port target (used by BT proxy peer dialers
// and shared transports) against localhost, malformed hosts, and restricted canonical/non-canonical IPs.
func ValidateDialTarget(hostOrHostPort string, allowLoopback bool) error {
	host := strings.TrimSpace(hostOrHostPort)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return fmt.Errorf("%w: empty target host", ErrBlockedTarget)
	}
	if (host == "localhost" || strings.HasSuffix(host, ".localhost")) && !allowLoopback {
		return fmt.Errorf("%w: loopback host %q", ErrBlockedTarget, host)
	}
	addr, isIP, malformed := ParseHostAddr(host)
	if malformed {
		return fmt.Errorf("%w: malformed target host %q", ErrBlockedTarget, host)
	}
	if isIP {
		return checkRestrictedIP(addr, allowLoopback)
	}
	return nil
}

// ValidateHTTPTarget enforces scheme, host, and literal-IP SSRF boundaries on any outbound
// HTTP(S) target URL (including Hop 0 under explicit or environment proxy configurations).
// Unspecified (0.0.0.0, ::), link-local (169.254.0.0/16, fe80::/10, %zone, IPv4-mapped IPv6),
// and non-canonical IPv4 equivalents (127.1, 0177.0.0.1, 0x7f000001, 2130706433, 2852039166, 0)
// are ALWAYS classified accurately; loopback targets are allowed only when allowLoopback is true.
func ValidateHTTPTarget(target *url.URL, allowLoopback bool) error {
	if target == nil {
		return fmt.Errorf("%w: empty target URL", ErrBlockedTarget)
	}
	scheme := strings.ToLower(strings.TrimSpace(target.Scheme))
	if scheme != "http" && scheme != "https" {
		return &url.Error{Op: "request", URL: target.String(), Err: fmt.Errorf("%w: unsupported target scheme %q", ErrBlockedTarget, target.Scheme)}
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(target.Hostname()), "."))
	if host == "" {
		return &url.Error{Op: "request", URL: target.String(), Err: fmt.Errorf("%w: empty target host", ErrBlockedTarget)}
	}
	if (host == "localhost" || strings.HasSuffix(host, ".localhost")) && !allowLoopback {
		return &url.Error{Op: "request", URL: target.String(), Err: fmt.Errorf("%w: blocked request to loopback host", ErrBlockedTarget)}
	}
	addr, isIP, malformed := ParseHostAddr(host)
	if malformed {
		return &url.Error{Op: "request", URL: target.String(), Err: fmt.Errorf("%w: malformed target host", ErrBlockedTarget)}
	}
	if isIP {
		return validateRedirectAddr(addr, target, allowLoopback)
	}
	return nil
}

// ValidateHTTPRedirect blocks unsafe scheme hops, redirects to unspecified/link-local addresses
// (including non-canonical IPv4, RFC 6874 IPv6 %25zone literals, and IPv4-mapped IPv6), and
// redirects from non-loopback origins into loopback hosts/IPs.
func ValidateHTTPRedirect(orig, target *url.URL) error {
	if target == nil {
		return fmt.Errorf("%w: empty redirect target", ErrBlockedTarget)
	}
	origIsLoopback := orig != nil && IsLoopbackHost(orig.Hostname())
	return ValidateHTTPTarget(target, origIsLoopback)
}

func validateRedirectResolvedIPs(
	ctx context.Context,
	orig, target *url.URL,
	lookupFn func(context.Context, string) ([]net.IPAddr, error),
) error {
	if orig == nil || target == nil || IsLoopbackHost(orig.Hostname()) {
		return nil
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(target.Hostname()), "."))
	if host == "" {
		return nil
	}
	if _, isIP, _ := ParseHostAddr(host); isIP {
		return nil
	}
	if lookupFn == nil {
		lookupFn = net.DefaultResolver.LookupIPAddr
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	addrs, err := lookupFn(resolveCtx, host)
	cancel()
	if err != nil {
		return &url.Error{Op: "redirect", URL: target.String(), Err: err}
	}
	for _, a := range addrs {
		if addr, ok := netip.AddrFromSlice(a.IP); ok {
			if err := validateRedirectAddr(addr, target, false); err != nil {
				return err
			}
		}
	}
	return nil
}

type originLoopbackKey struct{}

// WithOriginURL records whether the initial request origin targets a loopback host so
// subsequent requests to a redirected FinalURL enforce the original URL's SSRF boundary.
// The first origin anchored on a context wins and is never overwritten by nested calls (e.g. Probe).
func WithOriginURL(ctx context.Context, rawOriginURL string) context.Context {
	if _, exists := originIsLoopbackFromContext(ctx); exists {
		return ctx
	}
	origLoopback := false
	if u, err := url.Parse(strings.TrimSpace(rawOriginURL)); err == nil && u.Host != "" {
		origLoopback = IsLoopbackHost(u.Hostname())
	}
	return context.WithValue(ctx, originLoopbackKey{}, origLoopback)
}

func originIsLoopbackFromContext(ctx context.Context) (bool, bool) {
	if ctx == nil {
		return false, false
	}
	v, ok := ctx.Value(originLoopbackKey{}).(bool)
	return v, ok
}

type reqProxyStateKey struct{}

type reqProxyState struct {
	mu        sync.RWMutex
	proxyAddr string
}

func (s *reqProxyState) set(addr string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.proxyAddr = strings.ToLower(addr)
	s.mu.Unlock()
}

func (s *reqProxyState) get() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.proxyAddr
}

func reqProxyStateFromContext(ctx context.Context) *reqProxyState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(reqProxyStateKey{}).(*reqProxyState)
	return st
}

type originTrackingRoundTripper struct {
	base                 *http.Transport
	forbidLoopback       bool
	pinnedLoopbackOrigin *url.URL
}

func (rt *originTrackingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil {
		ctx := req.Context()
		var allowLoopback bool
		if rt.forbidLoopback {
			allowLoopback = false
			ctx = context.WithValue(ctx, originLoopbackKey{}, false)
		} else if rt.pinnedLoopbackOrigin != nil {
			allowLoopback = SameOrigin(rt.pinnedLoopbackOrigin, req.URL)
			ctx = context.WithValue(ctx, originLoopbackKey{}, allowLoopback)
		} else if origLoopback, ok := originIsLoopbackFromContext(ctx); ok {
			allowLoopback = origLoopback
		} else {
			allowLoopback = IsLoopbackHost(req.URL.Hostname())
			ctx = WithOriginURL(ctx, req.URL.String())
		}
		// Attach a fresh per-request proxy dial state so DialContext never shares or poisons
		// allowed proxy addresses across schemes or unrelated requests.
		ctx = context.WithValue(ctx, reqProxyStateKey{}, &reqProxyState{})
		req = req.Clone(ctx)

		// Unconditionally validate Hop-0 & redirected targets even under explicit or env proxies.
		if err := ValidateHTTPTarget(req.URL, allowLoopback); err != nil {
			return nil, err
		}
	}
	return rt.base.RoundTrip(req)
}

func (rt *originTrackingRoundTripper) CloseIdleConnections() {
	rt.base.CloseIdleConnections()
}

func normalizeProxyDialAddr(pu *url.URL) string {
	if pu == nil || pu.Host == "" {
		return ""
	}
	if pu.Port() != "" {
		return strings.ToLower(pu.Host)
	}
	switch strings.ToLower(pu.Scheme) {
	case "https":
		return strings.ToLower(net.JoinHostPort(pu.Hostname(), "443"))
	case "socks5", "socks5h":
		return strings.ToLower(net.JoinHostPort(pu.Hostname(), "1080"))
	default:
		return strings.ToLower(net.JoinHostPort(pu.Hostname(), "80"))
	}
}

func matchesConfiguredEnvProxyAddr(addr string) bool {
	lowerAddr := strings.ToLower(strings.TrimSpace(addr))
	if lowerAddr == "" {
		return false
	}
	cfg := httpproxy.FromEnvironment()
	for _, raw := range []string{cfg.HTTPProxy, cfg.HTTPSProxy} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if norm, err := util.NormalizeProxyURL(raw); err == nil && norm != "" {
			if pu, perr := url.Parse(norm); perr == nil && normalizeProxyDialAddr(pu) == lowerAddr {
				return true
			}
		}
	}
	return false
}

func validateDialAddr(addr netip.Addr, origIsLoopback bool) error {
	return checkRestrictedIP(addr, origIsLoopback)
}

// dialValidatedAddrs implements lightweight RFC 8305 Happy Eyeballs across already-validated IPs
// so dual-stack hosts with a blackholed IPv6 path fall back to IPv4 in ~300ms instead of 20s.
func dialValidatedAddrs(ctx context.Context, baseDialer *net.Dialer, network, port string, addrs []net.IPAddr) (net.Conn, error) {
	if len(addrs) == 0 {
		return nil, errors.New("no addresses to dial")
	}
	if len(addrs) == 1 {
		return baseDialer.DialContext(ctx, network, net.JoinHostPort(addrs[0].IP.String(), port))
	}
	// Interleave IPv6 and IPv4 candidates so both address families are tried promptly.
	var v6, v4 []net.IPAddr
	for _, a := range addrs {
		if a.IP.To4() != nil {
			v4 = append(v4, a)
		} else {
			v6 = append(v6, a)
		}
	}
	ordered := make([]net.IPAddr, 0, len(addrs))
	for i := 0; i < len(v6) || i < len(v4); i++ {
		if i < len(v6) {
			ordered = append(ordered, v6[i])
		}
		if i < len(v4) {
			ordered = append(ordered, v4[i])
		}
	}

	dialCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		conn net.Conn
		err  error
	}
	resCh := make(chan result, len(ordered))
	var started int
	var lastErr error

	drainRemaining := func(rem int) {
		if rem <= 0 {
			return
		}
		go func() {
			for j := 0; j < rem; j++ {
				extra := <-resCh
				if extra.conn != nil {
					_ = extra.conn.Close()
				}
			}
		}()
	}

	launch := func(ip net.IP) {
		started++
		go func() {
			conn, err := baseDialer.DialContext(dialCtx, network, net.JoinHostPort(ip.String(), port))
			resCh <- result{conn: conn, err: err}
		}()
	}

	launch(ordered[0].IP)
	nextIdx := 1
	stagger := time.NewTimer(300 * time.Millisecond)
	defer stagger.Stop()

	received := 0
	for received < len(ordered) {
		if nextIdx < len(ordered) {
			select {
			case r := <-resCh:
				received++
				if r.err == nil {
					cancel()
					drainRemaining(started - received)
					return r.conn, nil
				}
				lastErr = r.err
				launch(ordered[nextIdx].IP)
				nextIdx++
				if !stagger.Stop() {
					select {
					case <-stagger.C:
					default:
					}
				}
				stagger.Reset(300 * time.Millisecond)
			case <-stagger.C:
				launch(ordered[nextIdx].IP)
				nextIdx++
				stagger.Reset(300 * time.Millisecond)
			case <-ctx.Done():
				cancel()
				drainRemaining(started - received)
				return nil, ctx.Err()
			}
		} else {
			select {
			case r := <-resCh:
				received++
				if r.err == nil {
					cancel()
					drainRemaining(started - received)
					return r.conn, nil
				}
				lastErr = r.err
			case <-ctx.Done():
				cancel()
				drainRemaining(started - received)
				return nil, ctx.Err()
			}
		}
	}
	return nil, lastErr
}

// ClientOptions configures a unified security-hardened HTTP client shared across HTTP, HLS, and BT.
type ClientOptions struct {
	ProxyURL             string
	ForbidLoopback       bool
	PinnedLoopbackOrigin *url.URL // When non-nil, loopback is permitted ONLY for this exact origin (used by HLS).
	LookupFn             func(context.Context, string) ([]net.IPAddr, error)
}

// NewScopedHTTPClient constructs a hardened HTTP client with a transport cleanup hook.
func NewScopedHTTPClient(opts ClientOptions) (*http.Client, func()) {
	cl, tr := newHTTPClientAndTransport(opts)
	return cl, tr.CloseIdleConnections
}

func NewHTTPClient(proxyURL string) *http.Client {
	cl, _ := newHTTPClientAndTransport(ClientOptions{ProxyURL: proxyURL})
	return cl
}

// NewRestrictedHTTPClient returns an HTTP client for untrusted sub-resources (such as
// BitTorrent WebSeeds, BEP 9 metainfo HTTP sources, and HTTP trackers) that unconditionally
// blocks loopback, link-local, unspecified targets, cross-host SSRF redirects, and DNS rebinding,
// while honoring explicit ProxyURL or system HTTP_PROXY/HTTPS_PROXY environment variables.
func NewRestrictedHTTPClient(proxyURL string) *http.Client {
	cl, _ := newHTTPClientAndTransport(ClientOptions{
		ProxyURL:       proxyURL,
		ForbidLoopback: true,
	})
	return cl
}

// NewRestrictedProxyAndDialer returns coordinated Proxy and DialContext functions suitable for
// third-party HTTP transports (such as anacrolix/torrent's tracker and webseed transports).
func NewRestrictedProxyAndDialer(proxyURL string) (
	proxyFunc func(*http.Request) (*url.URL, error),
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error),
) {
	return buildProxyAndDialer(ClientOptions{
		ProxyURL:       proxyURL,
		ForbidLoopback: true,
	})
}

func newHTTPClientWithLookup(
	proxyURL string,
	lookupFn func(context.Context, string) ([]net.IPAddr, error),
) *http.Client {
	cl, _ := newHTTPClientAndTransport(ClientOptions{
		ProxyURL: proxyURL,
		LookupFn: lookupFn,
	})
	return cl
}

func buildProxyAndDialer(opts ClientOptions) (
	proxyFunc func(*http.Request) (*url.URL, error),
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error),
) {
	baseDialer := &net.Dialer{
		Timeout:   20 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	lookupFn := opts.LookupFn
	if lookupFn == nil {
		lookupFn = net.DefaultResolver.LookupIPAddr
	}

	rawProxyStr := strings.TrimSpace(opts.ProxyURL)
	if rawProxyStr != "" {
		normProxy, err := util.NormalizeProxyURL(rawProxyStr)
		if err != nil || normProxy == "" {
			// Fail-closed: never silently bypass a malformed explicit proxy with direct traffic.
			proxyErr := fmt.Errorf("invalid proxy URL %q: %w", rawProxyStr, ErrBlockedTarget)
			proxyFunc = func(*http.Request) (*url.URL, error) { return nil, proxyErr }
			dialContext = func(context.Context, string, string) (net.Conn, error) { return nil, proxyErr }
			return proxyFunc, dialContext
		}
		parsed, perr := url.Parse(normProxy)
		if perr != nil || parsed.Host == "" {
			proxyErr := fmt.Errorf("invalid proxy URL %q: %w", rawProxyStr, ErrBlockedTarget)
			proxyFunc = func(*http.Request) (*url.URL, error) { return nil, proxyErr }
			dialContext = func(context.Context, string, string) (net.Conn, error) { return nil, proxyErr }
			return proxyFunc, dialContext
		}
		rawProxy := http.ProxyURL(parsed)
		expectedProxyAddr := normalizeProxyDialAddr(parsed)
		proxyFunc = func(req *http.Request) (*url.URL, error) {
			if opts.ForbidLoopback && req != nil && req.URL != nil {
				if verr := ValidateHTTPTarget(req.URL, false); verr != nil {
					return nil, verr
				}
			}
			return rawProxy(req)
		}
		// Fail closed: when an explicit proxy is configured, dialContext permits ONLY dialing the proxy itself.
		dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if !strings.EqualFold(addr, expectedProxyAddr) {
				return nil, fmt.Errorf("%w: direct dial to %q blocked while proxy is active", ErrBlockedTarget, addr)
			}
			return baseDialer.DialContext(ctx, network, addr)
		}
		return proxyFunc, dialContext
	}

	envProxyFunc := func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil {
			return nil, nil
		}
		return httpproxy.FromEnvironment().ProxyFunc()(req.URL)
	}
	proxyFunc = func(req *http.Request) (*url.URL, error) {
		if opts.ForbidLoopback && req != nil && req.URL != nil {
			if verr := ValidateHTTPTarget(req.URL, false); verr != nil {
				return nil, verr
			}
		}
		pu, err := envProxyFunc(req)
		st := reqProxyStateFromContext(req.Context())
		if st != nil {
			if err == nil && pu != nil && pu.Host != "" {
				st.set(normalizeProxyDialAddr(pu))
			} else {
				// Always clear stale proxy state when a redirect hop switches to direct (pu == nil).
				st.set("")
			}
		} else if opts.ForbidLoopback && (err != nil || pu == nil) && req != nil && req.URL != nil {
			// Guard third-party transports without originTrackingRoundTripper: if a direct target
			// shares host:port with a configured env proxy from another scheme, validate its DNS IPs here.
			targetAddr := strings.ToLower(net.JoinHostPort(normHost(req.URL), effectivePort(req.URL)))
			if matchesConfiguredEnvProxyAddr(targetAddr) {
				if verr := validateRedirectResolvedIPs(req.Context(), &url.URL{Scheme: "https", Host: "untrusted.invalid"}, req.URL, lookupFn); verr != nil {
					return nil, verr
				}
			}
		}
		return pu, err
	}

	pinnedHost := ""
	pinnedPort := ""
	if opts.PinnedLoopbackOrigin != nil {
		pinnedHost = normHost(opts.PinnedLoopbackOrigin)
		pinnedPort = effectivePort(opts.PinnedLoopbackOrigin)
	}

	// Fail-closed DialContext: resolves DNS once, validates every IP against restricted/loopback
	// ranges, and dials validated IPs directly with Happy Eyeballs (no DNS rebinding TOCTOU).
	dialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if st := reqProxyStateFromContext(ctx); st != nil {
			if pAddr := st.get(); pAddr != "" && strings.EqualFold(addr, pAddr) {
				return baseDialer.DialContext(ctx, network, addr)
			}
		} else if matchesConfiguredEnvProxyAddr(addr) {
			// Fallback for third-party transports without originTrackingRoundTripper (e.g. BT).
			return baseDialer.DialContext(ctx, network, addr)
		}

		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))

		origIsLoopback := false
		if !opts.ForbidLoopback {
			if opts.PinnedLoopbackOrigin != nil {
				// Strict host+port pin for HLS: prevents attacker domain on same port from hitting loopback.
				origIsLoopback = (h == pinnedHost && port == pinnedPort)
			} else {
				origIsLoopback, _ = originIsLoopbackFromContext(ctx)
			}
		}

		if (h == "localhost" || strings.HasSuffix(h, ".localhost")) && !origIsLoopback {
			return nil, fmt.Errorf("%w: blocked connection to loopback host", ErrBlockedTarget)
		}
		if parsedAddr, isIP, malformed := ParseHostAddr(h); malformed {
			return nil, fmt.Errorf("%w: malformed target host", ErrBlockedTarget)
		} else if isIP {
			if err := validateDialAddr(parsedAddr, origIsLoopback); err != nil {
				return nil, err
			}
			return baseDialer.DialContext(ctx, network, net.JoinHostPort(parsedAddr.String(), port))
		}

		resolveCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		addrs, err := lookupFn(resolveCtx, h)
		cancel()
		if err != nil {
			return nil, err
		}
		if len(addrs) == 0 {
			return nil, fmt.Errorf("no IP addresses resolved for %s", h)
		}
		for _, a := range addrs {
			ipAddr, ok := netip.AddrFromSlice(a.IP)
			if !ok {
				return nil, fmt.Errorf("%w: invalid resolved IP", ErrBlockedTarget)
			}
			if err := validateDialAddr(ipAddr, origIsLoopback); err != nil {
				return nil, err
			}
		}
		return dialValidatedAddrs(ctx, baseDialer, network, port, addrs)
	}
	return proxyFunc, dialContext
}

func newHTTPClientAndTransport(opts ClientOptions) (*http.Client, *http.Transport) {
	lookupFn := opts.LookupFn
	if lookupFn == nil {
		lookupFn = net.DefaultResolver.LookupIPAddr
	}

	hasExplicitProxy := strings.TrimSpace(opts.ProxyURL) != ""
	proxyFunc, dialContext := buildProxyAndDialer(opts)

	transport := &http.Transport{
		Proxy:                 proxyFunc,
		DialContext:           dialContext,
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

	cl := &http.Client{
		Transport: &originTrackingRoundTripper{
			base:                 transport,
			forbidLoopback:       opts.ForbidLoopback,
			pinnedLoopbackOrigin: opts.PinnedLoopbackOrigin,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 15 {
				return ErrRedirectLoop
			}
			if len(via) > 0 {
				if opts.ForbidLoopback {
					if err := ValidateHTTPTarget(req.URL, false); err != nil {
						return err
					}
				} else if opts.PinnedLoopbackOrigin != nil {
					allowLoopback := SameOrigin(opts.PinnedLoopbackOrigin, req.URL)
					if err := ValidateHTTPTarget(req.URL, allowLoopback); err != nil {
						return err
					}
				} else {
					if _, ok := originIsLoopbackFromContext(req.Context()); !ok {
						*req = *req.WithContext(WithOriginURL(req.Context(), via[0].URL.String()))
					}
					if err := ValidateHTTPRedirect(via[0].URL, req.URL); err != nil {
						return err
					}
				}
				if !hasExplicitProxy {
					if pu, perr := httpproxy.FromEnvironment().ProxyFunc()(req.URL); perr != nil || pu == nil {
						origForDNS := via[0].URL
						if opts.ForbidLoopback || (opts.PinnedLoopbackOrigin != nil && !SameOrigin(opts.PinnedLoopbackOrigin, req.URL)) {
							origForDNS = &url.URL{Scheme: "https", Host: "untrusted.invalid"}
						}
						if err := validateRedirectResolvedIPs(req.Context(), origForDNS, req.URL, lookupFn); err != nil {
							return err
						}
					}
				}
			}
			ApplyRedirectHeaderPolicy(req, via)
			return nil
		},
	}
	return cl, transport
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
	if _, sIsIP, sBad := ParseHostAddr(sHost); sIsIP || sBad {
		return false
	}
	if _, dIsIP, dBad := ParseHostAddr(dHost); dIsIP || dBad {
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
// only safe allowlisted headers (User-Agent, Accept, Accept-Language) and (if not downgraded) Referer.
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
		if lk == "user-agent" || lk == "accept" || lk == "accept-language" {
			out[k] = v
		} else if lk == "referer" && !downgraded {
			out[k] = v
		}
	}
	return out
}

// ScopeHeadersForRedirectLevel filters headers when following up a request on finalRaw
// that was reached by redirecting from origRaw, honoring the 0..3 monotonic taint level so:
// - Subdomain -> parent-domain 1-hop redirects (level 1) still forward valid domain Cookies,
// - Multi-hop cross-site bounces (level 2) strip Cookies & auth tokens even if finalRaw bounced back to origRaw,
// - HTTPS -> HTTP -> HTTPS downgrade bounces (level 3) also strip Referer (R14-06).
func ScopeHeadersForRedirectLevel(origRaw, finalRaw string, taintLevel int, headers map[string]string) map[string]string {
	if len(headers) == 0 {
		return headers
	}
	if taintLevel <= RedirectTaintNone && (origRaw == "" || finalRaw == "" || origRaw == finalRaw) {
		return headers
	}
	origURL, err1 := url.Parse(origRaw)
	finalURL, err2 := url.Parse(finalRaw)
	if err1 != nil || err2 != nil {
		// Fail closed on malformed URLs: preserve only non-sensitive allowlisted headers.
		return StripCredentialsForTaintedChain(headers, true)
	}
	downgraded := taintLevel >= RedirectTaintDowngrade ||
		(strings.EqualFold(origURL.Scheme, "https") && !strings.EqualFold(finalURL.Scheme, "https"))
	leftOrigin := taintLevel >= RedirectTaintOrigin || !SameOrigin(origURL, finalURL)
	if !leftOrigin && !downgraded {
		return headers
	}
	allowCookie := !downgraded && taintLevel < RedirectTaintCookie && CanForwardCookie(origURL, finalURL)

	out := make(map[string]string)
	for k, v := range headers {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "user-agent" || lk == "accept" || lk == "accept-language" {
			out[k] = v
		} else if lk == "cookie" && allowCookie {
			out[k] = v
		} else if lk == "referer" && !downgraded {
			out[k] = v
		}
	}
	return out
}

// ScopeHeadersForRedirectWithTaint filters headers when following up a request on finalRaw
// using boolean taint (treated conservatively as cookie-scope taint when true).
func ScopeHeadersForRedirectWithTaint(origRaw, finalRaw string, tainted bool, headers map[string]string) map[string]string {
	return ScopeHeadersForRedirectLevel(origRaw, finalRaw, EffectiveTaintLevel(tainted, 0), headers)
}

// ScopeHeadersForRedirect filters headers when following up a request on finalRaw
// that was reached by redirecting from origRaw.
func ScopeHeadersForRedirect(origRaw, finalRaw string, headers map[string]string) map[string]string {
	return ScopeHeadersForRedirectWithTaint(origRaw, finalRaw, false, headers)
}

// ParseContentRange strictly parses an RFC 9110 "bytes start-end/total" or "bytes start-end/*"
// Content-Range header, requiring the "bytes " unit prefix and non-negative monotonic offsets.
func ParseContentRange(cr string) (start, end, total int64, ok bool) {
	cr = strings.TrimSpace(cr)
	if len(cr) < 6 || !strings.EqualFold(cr[:6], "bytes ") {
		return 0, 0, -1, false
	}
	rest := strings.TrimSpace(cr[6:])
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return 0, 0, -1, false
	}
	rangePart := strings.TrimSpace(rest[:slash])
	totalPart := strings.TrimSpace(rest[slash+1:])
	dash := strings.IndexByte(rangePart, '-')
	if dash <= 0 {
		return 0, 0, -1, false
	}
	s, err1 := strconv.ParseInt(strings.TrimSpace(rangePart[:dash]), 10, 64)
	e, err2 := strconv.ParseInt(strings.TrimSpace(rangePart[dash+1:]), 10, 64)
	if err1 != nil || err2 != nil || s < 0 || e < s {
		return 0, 0, -1, false
	}
	if totalPart == "*" {
		return s, e, -1, true
	}
	t, err3 := strconv.ParseInt(totalPart, 10, 64)
	if err3 != nil || t <= 0 || e >= t {
		return 0, 0, -1, false
	}
	return s, e, t, true
}

// ParseContentRangeTotal parses total size from "bytes start-end/total" OR "bytes */total" (416).
func ParseContentRangeTotal(cr string) (int64, bool) {
	cr = strings.TrimSpace(cr)
	if len(cr) < 6 || !strings.EqualFold(cr[:6], "bytes ") {
		return 0, false
	}
	rest := strings.TrimSpace(cr[6:])
	slash := strings.LastIndexByte(rest, '/')
	if slash < 0 || slash+1 >= len(rest) {
		return 0, false
	}
	totalStr := strings.TrimSpace(rest[slash+1:])
	if totalStr == "*" {
		return 0, false
	}
	n, err := strconv.ParseInt(totalStr, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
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
