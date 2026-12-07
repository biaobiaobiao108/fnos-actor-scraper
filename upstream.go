package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const defaultBodyLimit int64 = 16 << 20

var nonPublicIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fec0::/10"),
	netip.MustParsePrefix("3fff::/20"),
}

const (
	defaultUpstreamDelayMS  = 20
	defaultUpstreamInFlight = 8
)

// Upstream 仍然使用全局限流：任意两次请求启动之间至少间隔 delay，
// 同时在途请求数有硬上限。区别是等待发生在请求之间而不是锁内，
// 因此多个请求可以重叠执行，慢请求不会阻塞其他来源。
// 除全局预算外，每个来源主机还有独立预算，避免对风控敏感的站点猛冲。
type Upstream struct {
	client  *http.Client
	limiter *requestLimiter
	mu      sync.Mutex
	paused  error
}

type upstreamHostLimits struct {
	interval    time.Duration
	maxInFlight int
}

// defaultHostLimits 按来源类型区分节奏：
// 图片 CDN 可以快一些；JavDB 等未知 HTML 来源沿用保守的 2 秒/单请求；
// Wikimedia API 使用较低的并发，避免触发站点限流。
func defaultHostLimits(host string) upstreamHostLimits {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	switch {
	case host == "raw.githubusercontent.com", host == "cdn.jsdelivr.net",
		host == "jdbstatic.com", strings.HasSuffix(host, ".jdbstatic.com"):
		return upstreamHostLimits{interval: 50 * time.Millisecond, maxInFlight: 4}
	case host == "wikidata.org", strings.HasSuffix(host, ".wikidata.org"),
		host == "wikimedia.org", strings.HasSuffix(host, ".wikimedia.org"):
		return upstreamHostLimits{interval: time.Second, maxInFlight: 1}
	default:
		// JavDB 镜像及其他 HTML 来源：维持旧版 2 秒串行节奏。
		return upstreamHostLimits{interval: 2 * time.Second, maxInFlight: 1}
	}
}

// requestLimiter 以“预约启动时间”的方式实现全局和按主机的限速。
// 锁只保护预约和计数，不覆盖网络 IO，所以并发请求可以同时进行。
type requestLimiter struct {
	interval    time.Duration
	maxInFlight int
	hostLimits  func(string) upstreamHostLimits

	mu       sync.Mutex
	inFlight int
	next     time.Time
	hosts    map[string]*hostState
	changed  chan struct{}
}

type hostState struct {
	limits   upstreamHostLimits
	inFlight int
	next     time.Time
}

func newRequestLimiter(interval time.Duration, maxInFlight int) *requestLimiter {
	return newRequestLimiterWithHosts(interval, maxInFlight, defaultHostLimits)
}

func newRequestLimiterWithHosts(interval time.Duration, maxInFlight int, hostLimits func(string) upstreamHostLimits) *requestLimiter {
	if interval < 0 {
		interval = 0
	}
	if maxInFlight < 1 {
		maxInFlight = 1
	}
	if hostLimits == nil {
		hostLimits = func(string) upstreamHostLimits { return upstreamHostLimits{} }
	}
	return &requestLimiter{
		interval:    interval,
		maxInFlight: maxInFlight,
		hostLimits:  hostLimits,
		hosts:       make(map[string]*hostState),
		changed:     make(chan struct{}),
	}
}

func (limiter *requestLimiter) acquire(ctx context.Context, hosts ...string) (func(), error) {
	host := ""
	if len(hosts) > 0 {
		host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hosts[0]), "."))
	}
	var state *hostState
	if host != "" {
		limiter.mu.Lock()
		state = limiter.hosts[host]
		if state == nil {
			state = &hostState{limits: limiter.hostLimits(host)}
			limiter.hosts[host] = state
		}
		limiter.mu.Unlock()
	}
	for {
		limiter.mu.Lock()
		if state != nil {
			if state.inFlight >= state.limits.maxInFlight {
				changed := limiter.changed
				limiter.mu.Unlock()
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-changed:
				}
				continue
			}
			if wait := time.Until(state.next); wait > 0 {
				limiter.mu.Unlock()
				if err := pause(ctx, wait); err != nil {
					return nil, err
				}
				continue
			}
		}
		if limiter.inFlight >= limiter.maxInFlight {
			changed := limiter.changed
			limiter.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-changed:
			}
			continue
		}
		now := time.Now()
		start := limiter.next
		if start.Before(now) {
			start = now
		}
		limiter.next = start.Add(limiter.interval)
		limiter.inFlight++
		if state != nil {
			state.next = start.Add(state.limits.interval)
			state.inFlight++
		}
		limiter.mu.Unlock()

		if wait := time.Until(start); wait > 0 {
			if err := pause(ctx, wait); err != nil {
				limiter.release(host)
				return nil, err
			}
		}
		var once sync.Once
		return func() { once.Do(func() { limiter.release(host) }) }, nil
	}
}

func (limiter *requestLimiter) release(host string) {
	limiter.mu.Lock()
	limiter.inFlight--
	if host != "" {
		if state := limiter.hosts[host]; state != nil && state.inFlight > 0 {
			state.inFlight--
		}
	}
	close(limiter.changed)
	limiter.changed = make(chan struct{})
	limiter.mu.Unlock()
}

type upstreamHTTPError struct {
	status int
	url    string
}

func (err *upstreamHTTPError) Error() string {
	return fmt.Sprintf("HTTP %d：%s", err.status, err.url)
}

func (err *upstreamHTTPError) Retryable() bool {
	return err.status == http.StatusTooManyRequests || err.status >= 500
}

func (err *upstreamHTTPError) PauseBatch() bool {
	return err.status == http.StatusForbidden || err.status == http.StatusTooManyRequests
}

type upstreamRequestError struct {
	target string
	err    error
}

func (err *upstreamRequestError) Error() string {
	return fmt.Sprintf("上游请求失败（%s）", err.target)
}

func (err *upstreamRequestError) Unwrap() error { return err.err }

type upstreamDialTarget struct {
	host  string
	addrs []netip.Addr
}

type upstreamDialTargetKey struct{}

func isBatchPauseError(err error) bool {
	var pause interface{ PauseBatch() bool }
	return errors.As(err, &pause) && pause.PauseBatch()
}

func isRetryableUpstreamError(err error) bool {
	if err == nil {
		return false
	}
	var retryable interface{ Retryable() bool }
	if errors.As(err, &retryable) {
		return retryable.Retryable()
	}
	var networkErr net.Error
	var pathErr *os.PathError
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.As(err, &networkErr) || errors.As(err, &pathErr) || errors.Is(err, fs.ErrPermission)
}

func NewUpstream() *Upstream {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 128
	transport.MaxIdleConnsPerHost = 32
	transport.MaxConnsPerHost = 32
	transport.IdleConnTimeout = 90 * time.Second
	dialer := &net.Dialer{Timeout: 25 * time.Second, KeepAlive: 30 * time.Second}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		target, _ := ctx.Value(upstreamDialTargetKey{}).(upstreamDialTarget)
		dialHost, port, err := net.SplitHostPort(address)
		if err != nil || target.host == "" || !sameHostname(target.host, dialHost) || len(target.addrs) == 0 {
			return dialer.DialContext(ctx, network, address)
		}
		return dialPublicAddresses(ctx, dialer, network, port, target.addrs)
	}
	client := &http.Client{Transport: transport, Timeout: 25 * time.Second}
	client.CheckRedirect = func(request *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return fmt.Errorf("上游重定向次数过多")
		}
		addresses, err := resolvePublicURL(request.Context(), request.URL)
		if err != nil {
			return fmt.Errorf("上游重定向目标不安全：%w", err)
		}
		target := upstreamDialTarget{host: request.URL.Hostname(), addrs: addresses}
		*request = *request.WithContext(context.WithValue(request.Context(), upstreamDialTargetKey{}, target))
		return nil
	}
	return &Upstream{client: client, limiter: newRequestLimiter(upstreamDelay(), upstreamInFlight())}
}

func upstreamDelay() time.Duration {
	value := defaultUpstreamDelayMS
	if parsed, err := strconv.Atoi(strings.TrimSpace(getenv("UPSTREAM_DELAY_MS", strconv.Itoa(defaultUpstreamDelayMS)))); err == nil {
		value = parsed
	}
	if value < 5 {
		value = 5
	}
	if value > 60000 {
		value = 60000
	}
	return time.Duration(value) * time.Millisecond
}

func upstreamInFlight() int {
	value := defaultUpstreamInFlight
	if parsed, err := strconv.Atoi(strings.TrimSpace(getenv("UPSTREAM_CONCURRENCY", strconv.Itoa(defaultUpstreamInFlight)))); err == nil {
		value = parsed
	}
	if value < 1 {
		value = 1
	}
	if value > 64 {
		value = 64
	}
	return value
}

func (u *Upstream) pauseError() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.paused
}

func (u *Upstream) Get(ctx context.Context, target string, headers map[string]string, limit int64) ([]byte, error) {
	if limit <= 0 || limit > defaultBodyLimit {
		limit = defaultBodyLimit
	}
	if err := u.pauseError(); err != nil {
		return nil, err
	}
	targetURL, err := url.Parse(target)
	if err != nil {
		return nil, fmt.Errorf("解析上游 URL 失败")
	}
	addresses, err := resolvePublicURL(ctx, targetURL)
	if err != nil {
		return nil, fmt.Errorf("上游地址校验失败（%s）：%w", safeURLForLog(targetURL.String()), err)
	}
	target = targetURL.String()
	dialTarget := upstreamDialTarget{host: targetURL.Hostname(), addrs: addresses}
	requestContext := context.WithValue(ctx, upstreamDialTargetKey{}, dialTarget)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := u.pauseError(); err != nil {
			return nil, err
		}
		var release func()
		if u.limiter != nil {
			release, err = u.limiter.acquire(ctx, targetURL.Hostname())
			if err != nil {
				return nil, err
			}
			// 排队期间可能已有其他请求触发 403/429，拿到名额后再确认一次。
			if err := u.pauseError(); err != nil {
				release()
				return nil, err
			}
		} else {
			release = func() {}
		}
		request, err := http.NewRequestWithContext(requestContext, http.MethodGet, target, nil)
		if err != nil {
			release()
			return nil, fmt.Errorf("构造上游请求失败（%s）", safeURLForLog(target))
		}
		for key, value := range headers {
			request.Header.Set(key, value)
		}
		if request.Header.Get("User-Agent") == "" {
			request.Header.Set("User-Agent", "FnOS-Actor-Scraper/0.3 (+local media metadata utility)")
		}
		response, requestErr := u.client.Do(request)
		if requestErr != nil {
			release()
			lastErr = requestErr
			if attempt < 2 {
				if err := pause(ctx, backoff(attempt)); err != nil {
					return nil, err
				}
				continue
			}
			return nil, &upstreamRequestError{target: safeURLForLog(target), err: requestErr}
		}
		if isRetryable(response.StatusCode) && attempt < 2 {
			wait := retryDelay(response, attempt)
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 512))
			response.Body.Close()
			release()
			fmt.Printf("上游返回 HTTP %d，等待 %s 后重试\n", response.StatusCode, wait.Round(time.Second))
			if err := pause(ctx, wait); err != nil {
				return nil, err
			}
			continue
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 512))
			response.Body.Close()
			release()
			httpErr := &upstreamHTTPError{status: response.StatusCode, url: safeURLForLog(target)}
			if httpErr.PauseBatch() {
				u.mu.Lock()
				u.paused = httpErr
				u.mu.Unlock()
			}
			return nil, httpErr
		}
		if response.ContentLength > limit {
			response.Body.Close()
			release()
			return nil, fmt.Errorf("上游响应超过 %d 字节限制", limit)
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, limit+1))
		response.Body.Close()
		release()
		if readErr != nil {
			return nil, readErr
		}
		if int64(len(body)) > limit {
			return nil, fmt.Errorf("上游响应超过 %d 字节限制", limit)
		}
		return body, nil
	}
	return nil, lastErr
}

func (u *Upstream) PauseError() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.paused
}

func (u *Upstream) ResetPause() {
	u.mu.Lock()
	u.paused = nil
	u.mu.Unlock()
}

func resolvePublicURL(ctx context.Context, target *url.URL) ([]netip.Addr, error) {
	if target == nil || !strings.EqualFold(target.Scheme, "https") || target.Hostname() == "" || target.User != nil || !isPublicHost(target.Hostname()) {
		return nil, fmt.Errorf("上游地址必须是无用户信息的公网 HTTPS URL")
	}
	return lookupPublicIPs(ctx, target.Hostname())
}

func lookupPublicIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	if address, err := netip.ParseAddr(host); err == nil {
		if !isPublicIP(address) {
			return nil, fmt.Errorf("目标地址不是公网 IP")
		}
		return []netip.Addr{address.Unmap()}, nil
	}
	addresses, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
	if err != nil {
		return nil, fmt.Errorf("解析公网主机名失败")
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("公网主机名没有 IP 地址")
	}
	result := make([]netip.Addr, 0, len(addresses))
	for _, address := range addresses {
		parsed, ok := netip.AddrFromSlice(address)
		if !ok || !isPublicIP(parsed) {
			return nil, fmt.Errorf("主机名解析到了非公网 IP")
		}
		result = append(result, parsed.Unmap())
	}
	return result, nil
}

func isPublicIP(address netip.Addr) bool {
	if !address.IsValid() || address.Zone() != "" {
		return false
	}
	address = address.Unmap()
	if !address.IsGlobalUnicast() || address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsMulticast() || address.IsUnspecified() {
		return false
	}
	for _, prefix := range nonPublicIPPrefixes {
		if prefix.Contains(address) {
			return false
		}
	}
	return true
}

func dialPublicAddresses(ctx context.Context, dialer *net.Dialer, network, port string, addresses []netip.Addr) (net.Conn, error) {
	var failures []error
	for _, address := range addresses {
		connection, err := dialer.DialContext(ctx, network, net.JoinHostPort(address.String(), port))
		if err == nil {
			return connection, nil
		}
		failures = append(failures, err)
	}
	if len(failures) == 0 {
		return nil, fmt.Errorf("目标主机没有可用地址")
	}
	return nil, errors.Join(failures...)
}

func sameHostname(left, right string) bool {
	return strings.EqualFold(strings.TrimSuffix(left, "."), strings.TrimSuffix(right, "."))
}

func safeURLForLog(value string) string {
	target, err := url.Parse(value)
	if err != nil {
		return "<无效 URL>"
	}
	target.User = nil
	target.RawQuery = ""
	target.ForceQuery = false
	target.Fragment = ""
	target.RawFragment = ""
	return target.String()
}

func errorPreview(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	text := strings.Join(strings.Fields(string(body)), " ")
	if len(text) > 256 {
		text = text[:256]
		for !utf8.ValidString(text) {
			text = text[:len(text)-1]
		}
		text += "…"
	}
	return ": " + text
}

func isRetryable(status int) bool {
	return status == 429 || status == 500 || status == 502 || status == 503 || status == 504
}

func retryDelay(response *http.Response, attempt int) time.Duration {
	value := strings.TrimSpace(response.Header.Get("Retry-After"))
	if seconds, err := strconv.Atoi(value); err == nil && seconds > 0 {
		if seconds >= int((60*time.Second)/time.Second) {
			return 60 * time.Second
		}
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil && time.Until(date) > 0 {
		return min(time.Until(date), 60*time.Second)
	}
	return backoff(attempt)
}

func backoff(attempt int) time.Duration {
	return min(time.Second*time.Duration(1<<attempt), 15*time.Second)
}

func pause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func fetchText(ctx context.Context, u *Upstream, target string) (string, error) {
	body, err := u.Get(ctx, target, map[string]string{"Accept": "text/html,application/json;q=0.9,*/*;q=0.8"}, defaultBodyLimit)
	return string(body), err
}

func fetchJSON(ctx context.Context, u *Upstream, target string, destination any) error {
	body, err := u.Get(ctx, target, map[string]string{"Accept": "application/json"}, defaultBodyLimit)
	if err != nil {
		return err
	}
	if err := jsonUnmarshal(body, destination); err != nil {
		return fmt.Errorf("解析上游 JSON 失败：%w", err)
	}
	return nil
}

func urlQuery(base string, values url.Values) string {
	if strings.Contains(base, "?") {
		return base + "&" + values.Encode()
	}
	return base + "?" + values.Encode()
}
