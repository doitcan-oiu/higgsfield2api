package service

import (
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
)

func readInput(w http.ResponseWriter, r *http.Request) (input, error) {
	var p input
	r.Body = http.MaxBytesReader(w, r.Body, maxImage+(128<<10))
	typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return p, errors.New("Expected application/json or multipart/form-data.")
	}
	switch typ {
	case "application/json":
		var fields struct {
			Model   string      `json:"model"`
			Prompt  string      `json:"prompt"`
			Seconds json.Number `json:"seconds"`
			Size    string      `json:"size"`
		}
		if err := decodeJSON(r.Body, &fields); err != nil {
			return p, errors.New("Invalid video JSON. Use model, prompt, seconds, and size.")
		}
		p = input{Model: fields.Model, Prompt: fields.Prompt, Seconds: string(fields.Seconds), Size: fields.Size}
	case "multipart/form-data":
		reader, err := r.MultipartReader()
		if err != nil {
			return p, err
		}
		seen := map[string]bool{}
		for {
			part, err := reader.NextPart()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return p, err
			}
			name := part.FormName()
			if seen[name] {
				return p, errors.New("Duplicate form field.")
			}
			seen[name] = true
			if name == "input_reference" {
				if part.FileName() == "" {
					return p, errors.New("input_reference requires an uploaded file.")
				}
				p.Reference, err = io.ReadAll(io.LimitReader(part, maxImage+1))
				if err != nil {
					return p, err
				}
				if len(p.Reference) == 0 || len(p.Reference) > maxImage {
					return p, errors.New("Upload a nonempty reference image up to 10 MiB.")
				}
				continue
			}
			if part.FileName() != "" {
				return p, errors.New("Unexpected file field.")
			}
			b, err := io.ReadAll(io.LimitReader(part, 32769))
			if err != nil {
				return p, err
			}
			if len(b) > 32768 {
				return p, errors.New("Form field is too large.")
			}
			switch name {
			case "model":
				p.Model = string(b)
			case "prompt":
				p.Prompt = string(b)
			case "seconds":
				p.Seconds = string(b)
			case "size":
				p.Size = string(b)
			default:
				return p, errors.New("Unknown form field.")
			}
		}
	default:
		return p, errors.New("Expected application/json or multipart/form-data.")
	}
	return p, nil
}
