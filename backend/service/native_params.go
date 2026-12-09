package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"regexp"
	"strconv"
	"strings"
)

func decodeNativeWorker(r io.Reader, dest any) error {
	fields, err := decodeNativeJSON(r)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	d.DisallowUnknownFields()
	return d.Decode(dest)
}

var nativeIdentifier = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:/-]{0,159}$`)
var mediaRole = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,79}$`)
var nativeKeySeparators = strings.NewReplacer("_", "", "-", "")

const (
	maxNativeNodes      = 32768
	maxNativeKeyBytes   = 256
	maxNativeTextBytes  = 256 << 10
	maxNativeFormFields = 256
	maxNativeFormText   = 512 << 10
)

func validateNativeModel(model string) error {
	if !nativeIdentifier.MatchString(model) {
		return errors.New("model must be a valid model identifier up to 160 characters")
	}
	return nil
}

// Decode before normalizing so duplicate members cannot silently change the
// billed model, routing intent or a native parameter in a nested object.
func decodeNativeJSON(r io.Reader) (map[string]any, error) {
	d := json.NewDecoder(r)
	d.UseNumber()
	nodes := 0
	var read func(int, string) (any, error)
	read = func(depth int, field string) (any, error) {
		nodes++
		if nodes > maxNativeNodes {
			return nil, errors.New("JSON contains too many values")
		}
		if depth > 32 {
			return nil, errors.New("JSON nesting exceeds 32 levels")
		}
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		switch t {
		case json.Delim('{'):
			o := map[string]any{}
			for d.More() {
				key, err := d.Token()
				if err != nil {
					return nil, err
				}
				k, ok := key.(string)
				if !ok {
					return nil, errors.New("invalid JSON object member")
				}
				if len(k) > maxNativeKeyBytes {
					return nil, errors.New("JSON field names must contain at most 256 bytes")
				}
				if _, ok := o[k]; ok {
					return nil, fmt.Errorf("duplicate field: %s", k)
				}
				v, err := read(depth+1, k)
				if err != nil {
					return nil, err
				}
				o[k] = v
			}
			_, err = d.Token()
			return o, err
		case json.Delim('['):
			a := []any{}
			for d.More() {
				v, err := read(depth+1, "")
				if err != nil {
					return nil, err
				}
				a = append(a, v)
			}
			_, err = d.Token()
			return a, err
		default:
			if s, ok := t.(string); ok {
				limit := maxNativeTextBytes
				if field == "data" || field == "reference" {
					limit = (maxMediaFile + 2) / 3 * 4
				}
				if len(s) > limit {
					return nil, errors.New("JSON string exceeds its size limit")
				}
			}
			if n, ok := t.(json.Number); ok && len(n) > 128 {
				return nil, errors.New("JSON number is too long")
			}
			return t, nil
		}
	}
	v, err := read(0, "")
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("expected one JSON object")
	}
	o, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("expected a JSON object")
	}
	return o, nil
}

func mergeNativeParams(fields map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(fields))
	for key, value := range fields {
		if key != "params" {
			out[key] = value
		}
	}
	if value, found := fields["params"]; found {
		params, ok := value.(map[string]any)
		if !ok {
			return nil, errors.New("params must be an object")
		}
		for key, value := range params {
			if _, found := out[key]; found {
				return nil, fmt.Errorf("duplicate field in params: %s", key)
			}
			out[key] = value
		}
	}
	return out, nil
}

func parseNativeFormField(raw string) (any, error) {
	value, err := decodeNativeJSON(strings.NewReader(`{"value":` + raw + `}`))
	if err == nil {
		return value["value"], nil
	}
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return nil, err
	}
	return raw, nil
}

func nativeNumber(value any) (float64, bool) {
	var n float64
	var err error
	switch v := value.(type) {
	case json.Number:
		n, err = v.Float64()
	case float64:
		n = v
	case int:
		n = float64(v)
	case int64:
		n = float64(v)
	default:
		return 0, false
	}
	return n, err == nil && !math.IsNaN(n) && !math.IsInf(n, 0)
}

// Check small positive integer controls without rounding JSON decimals such
// as 1.00000000000000001 to an allowed batch size or frame count.
func nativeWholeInRange(value any, min, max int) bool {
	n, ok := nativeNumber(value)
	if !ok || n < float64(min) || n > float64(max) || math.Trunc(n) != n {
		return false
	}
	if num, ok := value.(json.Number); ok && strings.ContainsAny(string(num), ".eE") {
		r, ok := new(big.Rat).SetString(string(num))
		return ok && r.IsInt()
	}
	return true
}

func nativeScalarString(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case json.Number:
		return string(v), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	}
	return "", false
}

// Unknown model options pass through. These names instead belong to the
// authenticated gateway, or require its dedicated media/ownership validation.
func validateNativeParams(params map[string]any) error {
	nodes := 0
	var walk func(any, int) error
	walk = func(value any, depth int) error {
		nodes++
		if nodes > maxNativeNodes {
			return errors.New("native parameters contain too many values")
		}
		if depth > 32 {
			return errors.New("native parameters exceed 32 levels")
		}
		switch v := value.(type) {
		case map[string]any:
			for key, child := range v {
				if len(key) > maxNativeKeyBytes {
					return errors.New("native parameter names must contain at most 256 bytes")
				}
				canon := strings.ToLower(nativeKeySeparators.Replace(key))
				switch canon {
				case "ref", "useunlim", "usefreegens", "maxcredits", "unlimitedonly", "trialonly", "trialplan", "billing", "billingmode", "payment", "paymentmethod", "credits", "creditlimit", "workspace", "workspaceid", "expectedworkspace", "account", "accountid", "owner", "ownerid", "project", "projectid", "apikey", "token", "accesstoken", "authorization", "credentials", "proxy", "proxyurl", "draftupstreamid", "upstreamid", "callbackurl", "webhookurl":
					return fmt.Errorf("%s is controlled by the gateway", key)
				}
				if depth == 0 {
					switch canon {
					case "model", "prompt", "seconds", "size", "draftjobid", "params", "medias", "media", "mediaid", "mediaids", "reference", "inputreference", "referencepath", "imageurl", "videourl", "audiourl", "image", "images", "video", "videos", "audio", "audios", "mask", "startimage", "endimage", "referenceimage", "styleimage", "imagereferences", "videoreferences", "audioreferences", "referenceimages", "imageurls", "videourls", "audiourls":
						return fmt.Errorf("%s must use its dedicated request field", key)
					case "count", "n", "batchsize", "batch", "nsamples", "numsamples", "samplecount", "numimages", "numvideos", "numoutputs", "numresults", "samples":
						if !nativeWholeInRange(child, 1, 1) {
							return errors.New("only count=1 is supported per task")
						}
					case "draft":
						if _, ok := child.(bool); !ok {
							return errors.New("draft must be a boolean")
						}
					}
				}
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
		case []any:
			for _, child := range v {
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(params, 0); err != nil {
		return err
	}
	raw, err := json.Marshal(params)
	if err != nil || len(raw) > 128<<10 {
		return errors.New("native parameters must be valid JSON up to 128 KiB")
	}
	return nil
}
