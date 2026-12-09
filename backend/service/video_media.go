package service

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
)

const (
	maxMediaFile    = 40 << 20
	maxMediaTotal   = 64 << 20
	maxMediaRequest = 96 << 20
	maxMediaCount   = 50
)

// Media bytes are uploaded by the selected worker. Client-provided upstream
// media IDs, URLs and local paths never cross the public request boundary.
type VideoMedia struct {
	Role string `json:"role"`
	Data []byte `json:"data"`
}

type mediaInfo struct {
	Kind, MIME, Suffix string
	Duration           float64 // Seconds, zero when the container has no readable duration.
	Width, Height      int
}

func parseNativeMedias(value any) ([]VideoMedia, error) {
	raw, err := json.Marshal(value)
	if err != nil || value == nil {
		return nil, errors.New("medias must be an array of {role,data} objects")
	}
	var medias []VideoMedia
	if err := decodeJSON(bytes.NewReader(raw), &medias); err != nil || medias == nil {
		return nil, errors.New("medias must contain role and base64-encoded data only")
	}
	return medias, validateVideoMedias(medias)
}

func validateVideoMedias(medias []VideoMedia) error {
	if len(medias) > maxMediaCount {
		return fmt.Errorf("at most %d media references are allowed", maxMediaCount)
	}
	total := 0
	for _, media := range medias {
		if !mediaRole.MatchString(media.Role) {
			return errors.New("media role must be an identifier up to 80 characters")
		}
		total += len(media.Data)
		if total > maxMediaTotal {
			return errors.New("combined reference media exceeds 64 MiB")
		}
		if _, err := mediaTypeOf(media.Data); err != nil {
			return err
		}
	}
	return nil
}

// Upload and validation need only the type, which is available from the header.
func mediaTypeOf(data []byte) (mediaInfo, error) {
	if len(data) == 0 || len(data) > maxMediaFile {
		return mediaInfo{}, errors.New("each reference media must be nonempty and at most 40 MiB")
	}
	mime := http.DetectContentType(data)
	switch mime {
	case "image/png":
		return mediaInfo{Kind: "image", MIME: mime, Suffix: ".png"}, nil
	case "image/jpeg":
		return mediaInfo{Kind: "image", MIME: mime, Suffix: ".jpg"}, nil
	case "image/webp":
		return mediaInfo{Kind: "image", MIME: mime, Suffix: ".webp"}, nil
	case "image/gif":
		return mediaInfo{Kind: "image", MIME: mime, Suffix: ".gif"}, nil
	case "audio/mpeg":
		return mediaInfo{Kind: "audio", MIME: mime, Suffix: ".mp3"}, nil
	case "audio/ogg", "application/ogg":
		return mediaInfo{Kind: "audio", MIME: "audio/ogg", Suffix: ".ogg"}, nil
	case "audio/wave", "audio/wav", "audio/x-wav":
		return mediaInfo{Kind: "audio", MIME: "audio/wav", Suffix: ".wav"}, nil
	case "video/webm":
		return mediaInfo{Kind: "video", MIME: mime, Suffix: ".webm"}, nil
	}
	if len(data) >= 8 && (string(data[4:8]) == "ftyp" || string(data[4:8]) == "moov" || string(data[4:8]) == "wide") {
		info := mediaInfo{Kind: "video", MIME: "video/mp4", Suffix: ".mp4"}
		if len(data) >= 12 && string(data[4:8]) == "ftyp" {
			brand := string(data[8:12])
			if brand == "qt  " {
				info.MIME, info.Suffix = "video/quicktime", ".mov"
			} else if strings.HasPrefix(brand, "M4A") || strings.HasPrefix(brand, "M4B") {
				info.Kind, info.MIME, info.Suffix = "audio", "audio/mp4", ".m4a"
			}
		}
		return info, nil
	}
	if bytes.HasPrefix(data, []byte("fLaC")) {
		return mediaInfo{Kind: "audio", MIME: "audio/flac", Suffix: ".flac"}, nil
	}
	// MP3 frames without an ID3 header are not recognized by net/http.
	if len(data) >= 4 && data[0] == 0xff && data[1]&0xe0 == 0xe0 && data[1]&6 != 0 && data[2]&0xf0 != 0xf0 {
		return mediaInfo{Kind: "audio", MIME: "audio/mpeg", Suffix: ".mp3"}, nil
	}
	return mediaInfo{}, errors.New("unsupported reference media; use an image, MP4/MOV/WebM video, or MP3/WAV/M4A/OGG/FLAC audio")
}

func mediaMetadata(data []byte) (mediaInfo, error) {
	info, err := mediaTypeOf(data)
	if err != nil {
		return mediaInfo{}, err
	}
	switch info.MIME {
	case "video/webm":
		info.Duration, info.Width, info.Height = webmMetadata(data)
	case "video/mp4", "video/quicktime", "audio/mp4":
		info.Duration, info.Width, info.Height = mp4Metadata(data)
	case "audio/wav":
		info.Duration = wavDuration(data)
	}
	return info, nil
}

// WebM is an EBML container. Only visit metadata masters, never clusters or
// encoded frames. A streaming Segment may use an unknown length.
func webmMetadata(data []byte) (duration float64, width, height int) {
	var ticks float64
	scale := uint64(1000000) // WebM's default timestamp scale is one millisecond.
	budget := 100000
	uintValue := func(b []byte) uint64 {
		if len(b) == 0 || len(b) > 8 {
			return 0
		}
		var out uint64
		for _, v := range b {
			out = out<<8 | uint64(v)
		}
		return out
	}
	var walk func([]byte, int)
	walk = func(buf []byte, depth int) {
		if depth > 6 {
			return
		}
		for len(buf) >= 2 && budget > 0 {
			budget--
			id, idBytes, _ := ebmlInteger(buf, true)
			if idBytes == 0 {
				return
			}
			size, sizeBytes, unknown := ebmlInteger(buf[idBytes:], false)
			if sizeBytes == 0 {
				return
			}
			header := idBytes + sizeBytes
			if unknown {
				if id != 0x18538067 {
					return
				}
				size = uint64(len(buf) - header)
			}
			if size > uint64(len(buf)-header) {
				return
			}
			body := buf[header : header+int(size)]
			switch id {
			case 0x18538067, 0x1549A966, 0x1654AE6B, 0xAE, 0xE0: // Segment, Info, Tracks, TrackEntry, Video.
				walk(body, depth+1)
			case 0x2AD7B1:
				if n := uintValue(body); n > 0 {
					scale = n
				}
			case 0x4489:
				if len(body) == 4 {
					ticks = float64(math.Float32frombits(binary.BigEndian.Uint32(body)))
				}
				if len(body) == 8 {
					ticks = math.Float64frombits(binary.BigEndian.Uint64(body))
				}
			case 0xB0:
				if n := uintValue(body); n > 0 && n <= 16384 {
					width = int(n)
				}
			case 0xBA:
				if n := uintValue(body); n > 0 && n <= 16384 {
					height = int(n)
				}
			}
			buf = buf[header+int(size):]
		}
	}
	walk(data, 0)
	seconds := ticks * float64(scale) / 1e9
	if !math.IsNaN(seconds) && !math.IsInf(seconds, 0) && seconds > 0 && seconds <= 86400 {
		duration = seconds
	}
	return
}

func ebmlInteger(data []byte, identifier bool) (value uint64, length int, unknown bool) {
	if len(data) == 0 {
		return 0, 0, false
	}
	marker := byte(0x80)
	for length = 1; length <= 8 && data[0]&marker == 0; length++ {
		marker >>= 1
	}
	if length > 8 || length > len(data) || (identifier && length > 4) {
		return 0, 0, false
	}
	value = uint64(data[0])
	if !identifier {
		value &= uint64(marker - 1)
	}
	for _, b := range data[1:length] {
		value = value<<8 | uint64(b)
	}
	if !identifier {
		unknown = value == (uint64(1)<<(7*length))-1
	}
	return
}

func wavDuration(data []byte) float64 {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return 0
	}
	var rate, size uint32
	for offset := 12; offset+8 <= len(data); {
		n := int(binary.LittleEndian.Uint32(data[offset+4:]))
		if n < 0 || n > len(data)-offset-8 {
			return 0
		}
		chunk := data[offset+8 : offset+8+n]
		switch string(data[offset : offset+4]) {
		case "fmt ":
			if len(chunk) >= 12 {
				rate = binary.LittleEndian.Uint32(chunk[8:])
			}
		case "data":
			size = uint32(n)
		}
		offset += 8 + n + n%2
	}
	if rate > 0 {
		return float64(size) / float64(rate)
	}
	return 0
}

// Read only ISO BMFF container metadata. Bounded atom traversal never decodes
// media or launches a process, and ignores unknown or truncated boxes.
func mp4Metadata(data []byte) (duration float64, width, height int) {
	var walk func([]byte, int)
	walk = func(buf []byte, depth int) {
		if depth > 8 {
			return
		}
		for len(buf) >= 8 {
			size, header := uint64(binary.BigEndian.Uint32(buf)), uint64(8)
			if size == 1 {
				if len(buf) < 16 {
					return
				}
				size, header = binary.BigEndian.Uint64(buf[8:]), 16
			} else if size == 0 {
				size = uint64(len(buf))
			}
			if size < header || size > uint64(len(buf)) {
				return
			}
			body := buf[header:size]
			switch string(buf[4:8]) {
			case "moov", "trak", "mdia":
				walk(body, depth+1)
			case "mvhd":
				var scale uint32
				var ticks uint64
				if len(body) >= 20 && body[0] == 0 {
					scale, ticks = binary.BigEndian.Uint32(body[12:]), uint64(binary.BigEndian.Uint32(body[16:]))
				} else if len(body) >= 32 && body[0] == 1 {
					scale, ticks = binary.BigEndian.Uint32(body[20:]), binary.BigEndian.Uint64(body[24:])
				}
				if scale > 0 && ticks != math.MaxUint64 && ticks != math.MaxUint32 {
					duration = float64(ticks) / float64(scale)
				}
			case "tkhd":
				if len(body) >= 84 && (body[0] == 0 || (body[0] == 1 && len(body) >= 96)) {
					w := int(binary.BigEndian.Uint32(body[len(body)-8:]) >> 16)
					h := int(binary.BigEndian.Uint32(body[len(body)-4:]) >> 16)
					if w > 0 && h > 0 {
						width, height = w, h
					}
				}
			}
			buf = buf[size:]
		}
	}
	walk(data, 0)
	return
}
