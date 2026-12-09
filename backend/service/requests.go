package service

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"io"
	"mime"
	"net/http"
	"strings"
)

// Run after retired-model idempotency lookup and before reserving a new job.
func (p *input) validateVideoRequest() error {
	if err := p.validate(); err != nil {
		return err
	}
	checkImage := func(data []byte) error {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
			return errors.New("invalid reference image header")
		}
		return nil
	}
	if len(p.Reference) > 0 {
		if err := checkImage(p.Reference); err != nil {
			return err
		}
	}
	for _, media := range p.Medias {
		if strings.HasPrefix(http.DetectContentType(media.Data), "image/") {
			if err := checkImage(media.Data); err != nil {
				return err
			}
		}
	}
	return nil
}

func readInput(w http.ResponseWriter, r *http.Request) (input, error) {
	var p input
	r.Body = http.MaxBytesReader(w, r.Body, maxMediaRequest)
	typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return p, errors.New("Expected application/json or multipart/form-data.")
	}
	var fields map[string]any
	switch typ {
	case "application/json":
		fields, err = decodeNativeJSON(r.Body)
	case "multipart/form-data":
		fields, err = readVideoForm(r, &p)
	default:
		err = errors.New("Expected application/json or multipart/form-data.")
	}
	if err != nil {
		return p, err
	}
	files := p.Medias
	if len(p.Reference) != 0 {
		files = append(files, VideoMedia{Role: "input_reference", Data: p.Reference})
	}
	submittedFields := fields
	fields, err = mergeNativeParams(fields)
	if err != nil {
		return p, err
	}
	for _, key := range []string{"model", "prompt", "seconds", "size", "draft_job_id"} {
		value, exists := fields[key]
		if !exists {
			continue
		}
		var text string
		var ok bool
		if key == "seconds" {
			text, ok = nativeScalarString(value)
		} else {
			text, ok = value.(string)
		}
		if !ok {
			return p, fmt.Errorf("%s must be a string", key)
		}
		switch key {
		case "model":
			p.Model = text
		case "prompt":
			p.Prompt = text
		case "seconds":
			p.Seconds = text
		case "size":
			p.Size = text
		case "draft_job_id":
			p.DraftJobID = text
		}
		delete(fields, key)
	}
	if value, exists := fields["medias"]; exists {
		medias, err := parseNativeMedias(value)
		if err != nil {
			return p, err
		}
		p.Medias = append(p.Medias, medias...)
		delete(fields, "medias")
	}
	if err := validateNativeParams(fields); err != nil {
		return p, err
	}
	if len(fields) > 0 {
		p.Params = fields
	}
	recordRequest(r, submittedFields, files)
	return p, nil
}

func readVideoForm(r *http.Request, p *input) (map[string]any, error) {
	reader, err := r.MultipartReader()
	if err != nil {
		return nil, err
	}
	fields := map[string]any{}
	total := 0
	textBytes := 0
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		name := part.FormName()
		if len(name) == 0 || len(name) > maxNativeKeyBytes {
			return nil, errors.New("form field names must contain 1–256 bytes")
		}
		if part.FileName() != "" {
			role := strings.TrimSuffix(name, "[]")
			if !mediaRole.MatchString(role) || role == "params" || role == "medias" {
				return nil, errors.New("file field must name a media role")
			}
			if name == "input_reference" && len(p.Reference) > 0 {
				return nil, errors.New("Duplicate input_reference field.")
			}
			limit := maxMediaFile
			if name == "input_reference" {
				limit = maxImage
			}
			data, err := io.ReadAll(io.LimitReader(part, int64(limit)+1))
			if err != nil {
				return nil, err
			}
			if len(data) == 0 || len(data) > limit {
				return nil, errors.New("reference file is empty or exceeds its size limit")
			}
			total += len(data)
			if total > maxMediaTotal {
				return nil, errors.New("combined reference media exceeds 64 MiB")
			}
			if name == "input_reference" {
				p.Reference = data
			} else {
				p.Medias = append(p.Medias, VideoMedia{Role: role, Data: data})
			}
			if len(p.Medias)+boolInt(len(p.Reference) > 0) > maxMediaCount {
				return nil, errors.New("at most 50 media references are allowed")
			}
			continue
		}
		if name == "input_reference" {
			return nil, errors.New("input_reference requires an uploaded file")
		}
		if _, exists := fields[name]; exists {
			return nil, fmt.Errorf("duplicate field: %s", name)
		}
		if len(fields) >= maxNativeFormFields {
			return nil, errors.New("too many form fields")
		}
		data, err := io.ReadAll(io.LimitReader(part, (128<<10)+1))
		if err != nil || len(data) > 128<<10 {
			return nil, errors.New("form field exceeds 128 KiB")
		}
		textBytes += len(name) + len(data)
		if textBytes > maxNativeFormText {
			return nil, errors.New("combined form fields exceed 512 KiB")
		}
		switch name {
		case "model", "prompt", "size", "draft_job_id":
			fields[name] = string(data)
		default:
			value, err := parseNativeFormField(string(data))
			if err != nil {
				return nil, err
			}
			fields[name] = value
		}
	}
	return fields, nil
}
