package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
)

func canonicalVideoMIME(raw string) string {
	typ, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return ""
	}
	switch typ {
	case "video/mp4", "video/webm", "video/quicktime", "application/zip":
		return typ
	case "application/x-zip-compressed":
		return "application/zip"
	}
	return ""
}

func videoAssetExtension(typ string) string {
	switch typ {
	case "video/mp4":
		return ".mp4"
	case "video/webm":
		return ".webm"
	case "video/quicktime":
		return ".mov"
	case "application/zip":
		return ".exr.zip"
	}
	return ""
}

// A URL or MIME label alone must never authorize an arbitrary ZIP download.
// Only the job_status adapter's explicit exrUrl branch records application/zip.
func videoResultMIME(result toolObject, u *url.URL) string {
	if typ := canonicalVideoMIME(result.text("mimeType", "mime_type", "contentType", "content_type")); strings.HasPrefix(typ, "video/") {
		return typ
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".mov":
		return "video/quicktime"
	}
	return ""
}

// Inspect the original container bytes without decoding video or opening ZIPs.
// The EXR provenance and ZIP signature are both required; a .zip URL, a CDN
// Content-Type, or a client output_format parameter cannot establish provenance.
func videoAssetMIME(header []byte, expected string) (string, error) {
	zip := len(header) >= 30 && bytes.HasPrefix(header, []byte("PK\x03\x04"))
	if expected == "application/zip" {
		if zip {
			return expected, nil
		}
		return "", errors.New("EXR result is not a ZIP frame sequence")
	}
	if zip {
		return "", errors.New("ZIP result lacks EXR provenance")
	}
	if http.DetectContentType(header) == "video/webm" {
		return "video/webm", nil
	}
	if len(header) >= 8 {
		box := string(header[4:8])
		length := binary.BigEndian.Uint32(header[:4])
		if length == 0 || length == 1 || length >= 8 {
			switch box {
			case "moov", "wide", "mdat":
				// Older QuickTime containers have no ftyp box.
				return "video/quicktime", nil
			case "free":
				if expected == "video/quicktime" || expected == "video/mp4" {
					return expected, nil
				}
			case "ftyp":
				if len(header) >= 12 {
					brand := string(header[8:12])
					if brand == "qt  " {
						return "video/quicktime", nil
					}
					// ISO-BMFF also contains audio and still image formats.
					if !strings.HasPrefix(brand, "M4A") && !strings.HasPrefix(brand, "M4B") && !strings.HasPrefix(brand, "M4P") {
						switch brand {
						case "avif", "avis", "heic", "heix", "hevc", "hevx", "mif1", "msf1":
						default:
							return "video/mp4", nil
						}
					}
				}
			}
		}
	}
	return "", errors.New("unsupported video artifact")
}

// Full downloads can identify their real type from the stream. HEAD and
// middle ranges use safe CDN metadata or a type already reported for this job;
// an unknown type is left to the caller to probe from the beginning.
func videoResponseMIME(resp *http.Response, method, expected string) (string, error) {
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return "", nil
	}
	if method == http.MethodGet && resp.StatusCode == http.StatusOK {
		reader := bufio.NewReader(resp.Body)
		header, err := reader.Peek(512)
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}
		typ, err := videoAssetMIME(header, expected)
		resp.Body = struct {
			io.Reader
			io.Closer
		}{reader, resp.Body}
		return typ, err
	}
	declared, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	typ := canonicalVideoMIME(declared)
	if declared != "" && declared != "application/octet-stream" && typ == "" {
		return "", errors.New("upstream did not return a video artifact")
	}
	if expected == "application/zip" {
		if typ != "" && typ != "application/zip" {
			return "", errors.New("upstream changed the EXR artifact type")
		}
		return expected, nil
	}
	if typ == "application/zip" {
		return "", errors.New("ZIP result lacks EXR provenance")
	}
	if typ != "" {
		return typ, nil
	}
	return canonicalVideoMIME(expected), nil
}

func setVideoDownloadSafety(w http.ResponseWriter, typ, id string) {
	if typ != "application/zip" {
		return
	}
	if !identifier.MatchString(id) {
		id = "video"
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": id + ".exr.zip"}))
}

// Record observed container MIME only for the exact artifact that was read.
// This cannot grant ZIP provenance to a job that did not already have it.
func (s *Store) recordVideoMIME(ctx context.Context, j Job, typ string) error {
	if j.Kind != "video" || j.MIMEType == typ || canonicalVideoMIME(typ) == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET mime_type=? WHERE owner_id=? AND id=? AND kind='video'
		AND status='completed' AND result_url=? AND (?<>'application/zip' OR mime_type='application/zip')`,
		typ, j.OwnerID, j.ID, j.ResultURL, typ)
	return err
}
