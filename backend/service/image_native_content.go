package service

import (
	"encoding/xml"
	"errors"
	"image"
	_ "image/gif"
	"io"
	"mime"
	"net/http"
	"strings"
)

const maxImageSide = 8192

// Native artifacts are validated but not transcoded, so GIF animations and
// SVG vectors survive. Raster decoding stays within the existing pixel limit.
func imageAssetType(r io.ReadSeeker) (string, error) {
	cfg, format, err := image.DecodeConfig(r)
	if err == nil {
		if (format != "png" && format != "jpeg" && format != "webp" && format != "gif") || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > maxImageSide || cfg.Height > maxImageSide || int64(cfg.Width)*int64(cfg.Height) > 4096*4096 {
			return "", errors.New("invalid or oversized image")
		}
		if _, err := r.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		if _, _, err := image.Decode(r); err != nil {
			return "", err
		}
		return "image/" + format, nil
	}
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	decoder := xml.NewDecoder(r)
	depth, roots := 0, 0
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			if roots == 1 && depth == 0 {
				return "image/svg+xml", nil
			}
			return "", errors.New("invalid SVG document")
		}
		if err != nil {
			return "", errors.New("invalid image document")
		}
		switch token := token.(type) {
		case xml.StartElement:
			if depth == 0 {
				roots++
				if roots != 1 || token.Name.Local != "svg" || (token.Name.Space != "" && token.Name.Space != "http://www.w3.org/2000/svg") {
					return "", errors.New("image document is not SVG")
				}
			}
			depth++
			if depth > 128 {
				return "", errors.New("SVG nesting exceeds limit")
			}
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && strings.TrimSpace(strings.TrimPrefix(string(token), "\ufeff")) != "" {
				return "", errors.New("invalid SVG document")
			}
		case xml.Directive:
			// Go does not resolve external entities; rejecting directives also
			// avoids handing a document with a remote DTD to another viewer.
			return "", errors.New("SVG document directives are unsupported")
		}
	}
}

func imageAssetExtension(typ string) string {
	switch typ {
	case "image/png":
		return ".png"
	case "image/jpeg":
		return ".jpg"
	case "image/webp":
		return ".webp"
	case "image/gif":
		return ".gif"
	case "image/svg+xml":
		return ".svg"
	}
	return ""
}

// SVG is an active document format. Never render an upstream SVG in the
// gateway's browser origin, including signed links and administrator downloads.
func setImageDownloadSafety(w http.ResponseWriter, typ, id string) {
	if typ != "image/svg+xml" {
		return
	}
	if !identifier.MatchString(id) {
		id = "image"
	}
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": id + ".svg"}))
}
