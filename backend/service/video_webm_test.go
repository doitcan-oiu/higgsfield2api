package service

import (
	"encoding/binary"
	"math"
	"testing"
)

func testEBMLElement(id []byte, body []byte) []byte {
	out := append([]byte(nil), id...)
	if len(body) < 127 {
		out = append(out, byte(0x80|len(body)))
	} else {
		out = append(out, byte(0x40|len(body)>>8), byte(len(body)))
	}
	return append(out, body...)
}
func testWebM(ticks float64, scale []byte, unknownSegment, hasDuration bool) []byte {
	info := []byte{}
	if len(scale) > 0 {
		info = append(info, testEBMLElement([]byte{0x2a, 0xd7, 0xb1}, scale)...)
	}
	if hasDuration {
		stamp := make([]byte, 8)
		binary.BigEndian.PutUint64(stamp, math.Float64bits(ticks))
		info = append(info, testEBMLElement([]byte{0x44, 0x89}, stamp)...)
	}
	segment := testEBMLElement([]byte{0x15, 0x49, 0xa9, 0x66}, info)
	video := testEBMLElement([]byte{0xb0}, []byte{0x05, 0x00})
	video = append(video, testEBMLElement([]byte{0xba}, []byte{0x02, 0xd0})...)
	tracks := testEBMLElement([]byte{0x16, 0x54, 0xae, 0x6b}, testEBMLElement([]byte{0xae}, testEBMLElement([]byte{0xe0}, video)))
	segment = append(segment, tracks...)
	// http.DetectContentType reads DocType inside the EBML header.
	header := testEBMLElement([]byte{0x1a, 0x45, 0xdf, 0xa3}, testEBMLElement([]byte{0x42, 0x82}, []byte("webm")))
	if unknownSegment {
		return append(header, append([]byte{0x18, 0x53, 0x80, 0x67, 0xff}, segment...)...)
	}
	return append(header, testEBMLElement([]byte{0x18, 0x53, 0x80, 0x67}, segment)...)
}

func TestWebMContainerMetadata(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		ticks                float64
		scale                []byte
		unknown, hasDuration bool
		seconds              float64
	}{
		{"default scale", 2500, nil, false, true, 2.5},
		{"explicit scale and unknown segment", 125, []byte{0x98, 0x96, 0x80}, true, true, 1.25},
		{"missing duration", 0, nil, false, false, 0},
		{"invalid duration", math.NaN(), nil, false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := testWebM(tc.ticks, tc.scale, tc.unknown, tc.hasDuration)
			info, err := mediaMetadata(data)
			if err != nil || info.Kind != "video" || info.Suffix != ".webm" || info.Duration != tc.seconds || info.Width != 1280 || info.Height != 720 {
				t.Fatalf("WebM metadata %+v %v", info, err)
			}
		})
	}
	for _, data := range [][]byte{{0x18, 0x53, 0x80, 0x67, 0x88, 0x01}, {0x18, 0x53, 0x80, 0x67, 0}} {
		duration, width, height := webmMetadata(data)
		if duration != 0 || width != 0 || height != 0 {
			t.Fatal("truncated WebM invented metadata")
		}
	}
}
