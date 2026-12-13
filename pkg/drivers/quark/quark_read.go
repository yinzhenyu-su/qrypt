package quark

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"time"

	"github.com/yinzhenyu/qrypt/pkg/drivers/internal/driverutil"
	"github.com/yinzhenyu/qrypt/pkg/logging"

	"github.com/yinzhenyu/qrypt/pkg/drive"
)

var errDownloadURLExpired = errors.New("quark: download url expired")

const downloadWarmupMinSize = 512 * 1024

const downloadChromeUA = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/146.0.0.0 Safari/537.36"

// A body that has been streaming for a while but delivers far below the CDN's
// normal rate is a slow edge, not a request failure: the transfer eventually
// completes, so retrying would only repeat the crawl on the same node. The
// thresholds are comfortably below the healthy distribution (body median
// ~3.6 MB/s, p10 ~1.7 MB/s) so normal variance never disqualifies an edge.
var (
	downloadSlowBodyGrace = 2 * time.Second
	downloadSlowBodyFloor = 1 << 20 // bytes per second
)

func (d *Driver) Read(ctx context.Context, entry drive.Entry, offset, size int64) (io.ReadCloser, error) {
	// Quark's CDN answers an out-of-range request with the whole object instead
	// of an empty 206, so clamp the request to the entry and answer EOF here.
	if entry.Size > 0 {
		if offset >= entry.Size {
			return io.NopCloser(bytes.NewReader(nil)), nil
		}
		if size > entry.Size-offset {
			size = entry.Size - offset
		}
	}
	start := time.Now()
	var staleURL string
	for urlAttempt := 0; urlAttempt < 2; urlAttempt++ {
		if urlAttempt > 0 {
			d.invalidateURL(entry.ID, staleURL)
		}
		download, err := d.downloadURL(ctx, entry.ID)
		if err != nil {
			logging.L.DebugfEvery("quark.read_url.error", time.Second, "[QUARK] ReadURL fid=%q offset=%d size=%d err=%v dur=%s", entry.ID, offset, size, err, time.Since(start))
			return nil, err
		}
		staleURL = download.url
		logging.L.DebugfEvery("quark.read_url", time.Second, "[QUARK] ReadURL fid=%q offset=%d size=%d refresh=%t cache_hit=%t dur=%s", entry.ID, offset, size, urlAttempt > 0, download.cacheHit, time.Since(start))
		if urlAttempt == 0 && size >= downloadWarmupMinSize {
			if err := d.warmDownloadConnection(ctx, entry.ID, download.url, download.cookie); errors.Is(err, errDownloadURLExpired) {
				continue
			}
		}

		body, edge, err := d.downloadBody(ctx, entry.ID, download.url, download.cookie, download.cacheHit, offset, size)
		if errors.Is(err, errDownloadURLExpired) {
			if urlAttempt == 0 {
				logging.L.DebugfEvery("quark.read_http.forbidden", time.Second, "[QUARK] ReadHTTP fid=%q offset=%d size=%d refresh_url=true", entry.ID, offset, size)
				continue
			}
			return nil, fmt.Errorf("quark: read: download url forbidden")
		}
		if err != nil {
			if urlAttempt == 0 && retryableHTTPError(err) {
				// A dial/refused/timeout failure points at the selected CDN
				// edge. Re-signing is the only way to reach a different host,
				// so replay once with a fresh URL instead of returning a dead
				// read to the mount: a stalled player would otherwise freeze
				// for as long as the retry budget of the bad edge lasts.
				logging.L.DebugfEvery("quark.read_http.edge_unreachable", time.Second, "[QUARK] ReadHTTP fid=%q offset=%d size=%d refresh_url=true err=%v", entry.ID, offset, size, err)
				continue
			}
			logging.L.DebugfEvery("quark.read_http.error", time.Second, "[QUARK] ReadHTTP fid=%q offset=%d size=%d err=%v", entry.ID, offset, size, err)
			return nil, err
		}
		trace := &traceReadCloser{
			ReadCloser: body,
			fid:        entry.ID,
			offset:     offset,
			size:       size,
			start:      time.Now(),
			onError: func(err error, read int64, providerTime time.Duration) {
				d.noteDownloadBodyError(ctx, edge, err)
			},
			onSlowBody: func(read int64, providerTime time.Duration) {
				d.noteDownloadSlowBody(edge, read, providerTime)
			},
		}
		// The limiter wraps the traced provider body: the user's download cap
		// paces the consumer, not the provider, so it can never look like a
		// stalled connection.
		return d.limiter.LimitDownload(ctx, trace), nil
	}
	return nil, fmt.Errorf("quark: read: download url refresh failed")
}

// noteDownloadBodyError swaps the download connection after a *failed* body
// read. A caller-driven cancellation is not a failure: the read layer cancels
// bodies for seeks, closed handles, and released prefetch, and none of those
// say anything about the CDN edge. Penalizing them would rotate the connection
// pool on every seek and send the next Range to a cold edge.
//
// A fetch the read layer abandoned because the provider stalled or exceeded its
// budget is different: the connection is not delivering, and the retry must
// not replay on it. The read layer marks that case with drive.ReadIdleStall
// as the request's cancel cause, so it stays distinguishable from a seek.
func (d *Driver) noteDownloadBodyError(ctx context.Context, edge string, err error) {
	if err == nil || errors.Is(err, io.EOF) {
		return
	}
	if isDownloadLifecycleError(err) && !errors.Is(context.Cause(ctx), drive.ReadIdleStall) && !errors.Is(context.Cause(ctx), drive.ReadTruncated) {
		return
	}
	if edge != "" {
		d.cl.edges.penalizeAddr(edge, "body read failed")
	}
	d.cl.markDownloadFailed("download body failed: " + err.Error())
}

// noteDownloadSlowBody swaps the download connection after a body that
// delivered the whole range but crawled. A slow body is not a retryable
// failure: the range is complete, so re-reading it would only repeat the same
// transfer. The next request should still avoid the edge, which is why this
// only penalizes and rotates.
//
// traceReadCloser measures provider-side Read time, and the download limiter
// paces the consumer after the provider read returns, so a user-imposed rate
// limit never looks slow here. Cancelled or truncated bodies never reach this
// path: they report through noteDownloadBodyError instead.
func (d *Driver) noteDownloadSlowBody(edge string, read int64, busy time.Duration) {
	if edge == "" || read <= 0 || busy < downloadSlowBodyGrace {
		return
	}
	speed := float64(read) / busy.Seconds()
	if speed >= float64(downloadSlowBodyFloor) {
		return
	}
	d.cl.edges.penalizeAddr(edge, "slow body")
	d.cl.markDownloadFailed(fmt.Sprintf("download body slow: %d bytes in %s (%.0f B/s)", read, busy, speed))
	logging.L.DebugfEvery("quark.read_body.slow", time.Second, "[QUARK] ReadBody slow edge=%s read=%d busy=%s speed=%.0fB/s", edge, read, busy, speed)
}

// isEdgeTimeout reports whether err is a request/response timeout that points
// at the selected edge rather than at the provider as a whole.
func isEdgeTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// isDownloadLifecycleError reports whether err can come from the read layer or
// the request lifetime ending instead of a provider connection failure.
func isDownloadLifecycleError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	message := err.Error()
	return strings.Contains(message, "response body closed") || strings.Contains(message, "read on closed")
}

// downloadBody opens one bounded Range request. Parallel sub-ranges are the
// read domain's job (drive.ReadSource): keeping this
// driver single-stream lets the shared layer apply its fetch idle/total bounds
// and its truncated-body retry to every sub-range instead of hiding them
// behind an in-memory assembly inside the driver.
func (d *Driver) downloadBody(ctx context.Context, fid, downloadURL, cookieSnapshot string, urlCacheHit bool, offset, size int64) (io.ReadCloser, string, error) {
	resp, edge, err := d.downloadRange(ctx, fid, downloadURL, cookieSnapshot, urlCacheHit, offset, size)
	if err != nil {
		return nil, edge, err
	}
	if err := checkQuarkReadStatus(ctx, resp); err != nil {
		resp.Body.Close()
		return nil, edge, err
	}
	return resp.Body, edge, nil
}

// checkQuarkReadStatus classifies a download response. In strict range mode a
// 200 means the CDN ignored the Range header: report ErrUnsupported so the
// read layer falls back to a single stream instead of treating the whole
// object as one sub-range.
func checkQuarkReadStatus(ctx context.Context, resp *http.Response) error {
	if resp.StatusCode == http.StatusForbidden {
		return errDownloadURLExpired
	}
	if drive.StrictRangeFromContext(ctx) && resp.StatusCode == http.StatusOK {
		return fmt.Errorf("quark: read: range ignored (status 200): %w", drive.ErrUnsupported)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("quark: read: unexpected status %d", resp.StatusCode)
	}
	return nil
}

// warmDownloadConnection establishes the CDN connection before the first
// user-visible Range request. Quark's first request to a signed download URL
// can include DNS/TCP/TLS setup and a slow cold CDN path; a one-byte Range
// keeps that cost out of the first seek. Warmup is best effort except for a
// 403, which means the URL must be refreshed before reading.
func (d *Driver) warmDownloadConnection(ctx context.Context, fid, downloadURL, cookieSnapshot string) error {
	if _, ok := d.downloadWarmupDone.Load(downloadURL); ok {
		return nil
	}
	_, err, _ := d.downloadWarmup.Do(downloadURL, func() (any, error) {
		if _, ok := d.downloadWarmupDone.Load(downloadURL); ok {
			return nil, nil
		}
		warmCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(warmCtx, http.MethodGet, downloadURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Range", "bytes=0-0")
		started := time.Now()
		resp, err := d.cl.doDownload(req, cookieSnapshot)
		event := drive.MetricEvent{
			Operation: "download_warmup",
			Method:    req.Method,
			URL:       driverutil.URL(req.URL),
			Status:    responseStatus(resp),
			Duration:  time.Since(started).String(),
			Attempt:   1,
			RemoteID:  fid,
			Requested: 1,
			Request: map[string]any{
				"range":    req.Header.Get("Range"),
				"url_host": req.URL.Host,
			},
			Response: map[string]any{},
			Error:    errorString(err),
		}
		if resp != nil {
			event.Response["content_length"] = resp.ContentLength
			event.Response["content_range"] = resp.Header.Get("Content-Range")
		}
		d.cl.recordMetric(ctx, event)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusForbidden {
			return nil, errDownloadURLExpired
		}
		if resp.StatusCode != http.StatusPartialContent {
			return nil, fmt.Errorf("quark: download warmup: unexpected status %d", resp.StatusCode)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1))
		d.downloadWarmupDone.Store(downloadURL, struct{}{})
		return nil, nil
	})
	return err
}

func (d *Driver) downloadRange(ctx context.Context, fid, downloadURL, cookieSnapshot string, urlCacheHit bool, offset, size int64) (*http.Response, string, error) {
	var lastErr error
	for attempt := 0; attempt <= quarkDownloadMaxRetries; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
		if err != nil {
			return nil, "", fmt.Errorf("quark: read: create request: %w", err)
		}
		if size > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+size-1))
		}
		var remoteAddr string
		var reused, wasIdle bool
		var idleTime time.Duration
		req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				reused = info.Reused
				wasIdle = info.WasIdle
				idleTime = info.IdleTime
				if info.Conn != nil && info.Conn.RemoteAddr() != nil {
					remoteAddr = info.Conn.RemoteAddr().String()
				}
			},
		}))

		httpStart := time.Now()
		resp, err := d.cl.doDownload(req, cookieSnapshot)
		event := drive.MetricEvent{
			Operation: "download",
			Method:    req.Method,
			URL:       driverutil.URL(req.URL),
			Status:    responseStatus(resp),
			Duration:  time.Since(httpStart).String(),
			Attempt:   attempt + 1,
			Retry:     attempt > 0,
			RemoteID:  fid,
			Offset:    offset,
			Requested: size,
			Request: map[string]any{
				"range":         req.Header.Get("Range"),
				"url_host":      req.URL.Host,
				"url_cache_hit": urlCacheHit,
			},
			Response: map[string]any{
				"remote_addr":       remoteAddr,
				"reused_connection": reused,
				"was_idle":          wasIdle,
				"idle_time_ms":      quarkDurationMillis(idleTime),
			},
			Error: errorString(err),
		}
		if resp != nil {
			event.Response["content_length"] = resp.ContentLength
			event.Response["content_range"] = resp.Header.Get("Content-Range")
			event.Response["accept_ranges"] = resp.Header.Get("Accept-Ranges")
		}
		d.cl.recordMetric(ctx, event)
		if err != nil {
			if remoteAddr != "" && ctx.Err() == nil && isEdgeTimeout(err) {
				d.cl.edges.penalizeAddr(remoteAddr, "request timeout")
			}
			lastErr = fmt.Errorf("quark: read: download: %w", err)
			logging.L.DebugfEvery("quark.read_http.error", time.Second, "[QUARK] ReadHTTP fid=%q offset=%d size=%d attempt=%d err=%v dur=%s", fid, offset, size, attempt+1, err, time.Since(httpStart))
			if attempt < quarkDownloadMaxRetries && retryableHTTPError(err) {
				if waitErr := retryWait(ctx, attempt); waitErr != nil {
					return nil, remoteAddr, waitErr
				}
				continue
			}
			return nil, remoteAddr, lastErr
		}
		logging.L.DebugfEvery("quark.read_http", time.Second, "[QUARK] ReadHTTP fid=%q offset=%d size=%d attempt=%d status=%d dur=%s", fid, offset, size, attempt+1, resp.StatusCode, time.Since(httpStart))
		if retryableHTTPStatus(resp.StatusCode) && attempt < quarkDownloadMaxRetries {
			resp.Body.Close()
			if waitErr := retryWait(ctx, attempt); waitErr != nil {
				return nil, remoteAddr, waitErr
			}
			continue
		}
		return resp, remoteAddr, nil
	}
	return nil, "", lastErr
}

func (d *Driver) getCachedURL(fid string) (cachedURL, bool) {
	if value, ok := d.urlCache.Load(fid); ok {
		cached := value.(cachedURL)
		if time.Now().Before(cached.expiry) {
			return cached, true
		}
	}
	return cachedURL{}, false
}

func (d *Driver) getURL(fid string) (string, bool) {
	cached, ok := d.getCachedURL(fid)
	return cached.url, ok
}

func (d *Driver) setURL(fid, url string) {
	d.setURLWithCookie(fid, url, d.cl.cookieValue())
}

func (d *Driver) setURLWithCookie(fid, url, cookieSnapshot string) {
	d.urlCache.Store(fid, cachedURL{url: url, cookie: cookieSnapshot, expiry: time.Now().Add(10 * time.Minute)})
}

func (d *Driver) invalidateURL(fid, staleURL string) {
	value, ok := d.urlCache.Load(fid)
	if !ok || value.(cachedURL).url != staleURL {
		return
	}
	d.urlCache.CompareAndDelete(fid, value)
	d.downloadWarmupDone.Delete(staleURL)
}

func (d *Driver) downloadURL(ctx context.Context, fid string) (downloadURLResult, error) {
	if cached, ok := d.getCachedURL(fid); ok {
		d.recordDownloadURLMetric(ctx, fid, cached.url, true, time.Now(), nil)
		return downloadURLResult{url: cached.url, cookie: cached.cookie, cacheHit: true}, nil
	}
	started := time.Now()
	fetch := func() (any, error) {
		if cached, ok := d.getCachedURL(fid); ok {
			return downloadURLResult{url: cached.url, cookie: cached.cookie, cacheHit: true}, nil
		}
		var resp downResp
		cookieSnapshot := d.cl.cookieValue()
		if err := d.cl.requestWithCookie(ctx, http.MethodPost, "/file/download", nil, map[string]any{
			"fids": []string{fid},
		}, &resp, cookieSnapshot); err != nil {
			return nil, fmt.Errorf("quark: get download url: %w", err)
		}
		if err := apiError(resp.respEnvelope); err != nil {
			return nil, err
		}
		if len(resp.Data) == 0 {
			return nil, fmt.Errorf("quark: no download url found")
		}
		url := resp.Data[0].DownloadURL
		d.setURLWithCookie(fid, url, cookieSnapshot)
		return downloadURLResult{url: url, cookie: cookieSnapshot}, nil
	}
	value, err, _ := d.urlFetch.Do(fid, fetch)
	if err != nil && ctx.Err() == nil && errors.Is(err, context.Canceled) {
		// The shared fetch was aborted through another caller's canceled
		// context (a prefetch window dropped by a seek, a closed handle). This
		// caller is still alive, so start a fresh fetch instead of surfacing a
		// cancellation it never asked for as an EIO.
		value, err, _ = d.urlFetch.Do(fid, fetch)
	}
	if err != nil {
		d.recordDownloadURLMetric(ctx, fid, "", false, started, err)
		return downloadURLResult{}, err
	}
	result := value.(downloadURLResult)
	d.recordDownloadURLMetric(ctx, fid, result.url, result.cacheHit, started, nil)
	return result, nil
}

type downloadURLResult struct {
	url      string
	cookie   string
	cacheHit bool
}

func (d *Driver) recordDownloadURLMetric(ctx context.Context, fid, rawURL string, cacheHit bool, started time.Time, err error) {
	host := ""
	if rawURL != "" {
		if u, parseErr := url.Parse(rawURL); parseErr == nil {
			host = u.Host
		}
	}
	d.cl.recordMetric(ctx, drive.MetricEvent{
		Operation: "download_url",
		RemoteID:  fid,
		Duration:  time.Since(started).String(),
		Request: map[string]any{
			"url_cache_hit": cacheHit,
		},
		Response: map[string]any{
			"url_host": host,
		},
		Error: errorString(err),
	})
}
