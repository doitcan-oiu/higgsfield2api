package service

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"time"
)

// HiggsMCP.exe uses this browser identity for media downloads only.
const mediaDownloadUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

func validMediaURL(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && (u.Port() == "" || u.Port() == "443")
}

// Follow only public HTTPS asset URLs. Resolve and connect to the very same
// address, including on redirects. Keep gateway credentials off CDN requests.
func mediaClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	dialer := net.Dialer{Timeout: 10 * time.Second}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			ip = ip.Unmap()
			if !ip.IsGlobalUnicast() || ip.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
				continue
			}
			c, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return c, nil
			}
		}
		return nil, errors.New("no reachable public asset address")
	}
	transport.ResponseHeaderTimeout = 25 * time.Second
	return &http.Client{Transport: transport, Timeout: 15 * time.Minute, CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if !validMediaURL(r.URL) || len(via) > 5 {
			return errors.New("invalid media redirect")
		}
		return nil
	}}
}

func (g *gateway) fetchAsset(ctx context.Context, method, raw, byteRange string) (*http.Response, error) {
	u, err := url.Parse(raw)
	if err != nil || !validMediaURL(u) {
		return nil, errors.New("invalid upstream media URL")
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", mediaDownloadUserAgent)
	if byteRange != "" {
		req.Header.Set("Range", byteRange)
	}
	return g.media.Do(req)
}

func (g *gateway) content(w http.ResponseWriter, r *http.Request, p project) {
	if v := r.URL.Query().Get("variant"); v != "" && v != "video" {
		apiError(w, 400, "invalid_request", "Only the video variant is available.")
		return
	}
	j, ok := g.find(w, r, p)
	if !ok {
		return
	}
	if j.Status != "completed" {
		apiError(w, 409, "video_unavailable", "Video content is available after successful completion.")
		return
	}
	archive, err := g.store.awaitMedia(r.Context(), j, 30*time.Second)
	if err != nil {
		archiveResponseError(w, err)
		return
	}
	if archive.Status == "ready" {
		g.serveStored(w, r, archive)
		return
	}
	resp, j, err := g.fetchCompletedAssetJob(r.Context(), j, r.Method, r.Header.Get("Range"))
	if err != nil {
		apiError(w, 502, "download_failed", "Could not retrieve the finished video.")
		return
	}
	defer resp.Body.Close()
	typ, err := videoResponseMIME(resp, r.Method, j.MIMEType)
	if err == nil && typ == "" && (resp.StatusCode == 200 || resp.StatusCode == 206) {
		// A HEAD or middle range from an octet-stream CDN needs a small
		// header probe; never label every native artifact as MP4.
		var head *http.Response
		head, err = g.fetchAsset(r.Context(), http.MethodGet, j.ResultURL, "bytes=0-511")
		if err == nil {
			defer head.Body.Close()
			if head.StatusCode == 200 || head.StatusCode == 206 {
				var data []byte
				data, err = io.ReadAll(io.LimitReader(head.Body, 512))
				if err == nil {
					typ, err = videoAssetMIME(data, j.MIMEType)
				}
			} else {
				err = errors.New("video header unavailable")
			}
		}
	}
	if err != nil {
		apiError(w, 502, "download_failed", "Upstream returned an invalid video artifact.")
		return
	}
	_ = g.store.recordVideoMIME(r.Context(), j, typ)
	serveMediaResponse(w, r, resp, typ)
}
