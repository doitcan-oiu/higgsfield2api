package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"maps"
	"mime"
	"net/http"
	"strings"
)

type imageFields struct {
	Model             string         `json:"model"`
	Prompt            string         `json:"prompt"`
	Size              string         `json:"size"`
	NativeSize        bool           `json:"-"`
	Quality           string         `json:"quality"`
	Background        string         `json:"background"`
	N                 *int           `json:"n"`
	ResponseFormat    string         `json:"response_format"`
	OutputFormat      string         `json:"output_format"`
	OutputCompression *int           `json:"output_compression"`
	Stream            bool           `json:"stream"`
	PartialImages     int            `json:"partial_images"`
	User              string         `json:"user"`
	Params            map[string]any `json:"params,omitempty"`
	Medias            []VideoMedia   `json:"medias,omitempty"`
}

// Top-level output options keep the OpenAI response contract. A model's native
// output_format can be supplied separately inside params without changing it.
func parseImageFields(fields map[string]any) (imageFields, error) {
	var f imageFields
	fields = maps.Clone(fields)
	if native, ok := fields["params"].(map[string]any); ok {
		_, f.NativeSize = native["size"]
	}
	response := make(map[string]any)
	responseKeys := []string{"n", "response_format", "output_format", "output_compression", "stream", "partial_images", "user"}
	for _, key := range responseKeys {
		if value, ok := fields[key]; ok {
			response[key] = value
			delete(fields, key)
		}
	}
	raw, err := json.Marshal(response)
	if err != nil {
		return f, err
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return f, errors.New("Invalid image response option type.")
	}
	params, err := mergeNativeParams(fields)
	if err != nil {
		return f, err
	}
	if value, exists := params["size"]; exists && value == nil {
		model, _ := params["model"].(string)
		if isGPTImage26(model) || model == "image_2_6" {
			delete(params, "size")
			f.NativeSize = false
		}
	}
	_, explicitSize := params["size"]
	for key, dest := range map[string]*string{"model": &f.Model, "prompt": &f.Prompt, "size": &f.Size} {
		if value, found := params[key]; found {
			text, ok := value.(string)
			if !ok {
				return f, fmt.Errorf("%s must be a string.", key)
			}
			*dest = text
			delete(params, key)
		}
	}
	_, legacy := imageModels[f.Model]
	if f.Model != "" && !legacy && explicitSize {
		f.NativeSize = true
	}
	if legacy || f.Model == "" {
		for key, dest := range map[string]*string{"quality": &f.Quality, "background": &f.Background} {
			if value, found := params[key]; found {
				text, ok := value.(string)
				if !ok {
					return f, fmt.Errorf("%s must be a string for this model.", key)
				}
				*dest = text
				delete(params, key)
			}
		}
	}
	if value, found := params["medias"]; found {
		f.Medias, err = parseNativeMedias(value)
		if err != nil {
			return f, err
		}
		delete(params, "medias")
	}
	for _, key := range responseKeys {
		if _, found := params[key]; found && key != "output_format" {
			return f, fmt.Errorf("%s must be a top-level response option.", key)
		}
	}
	if len(params) != 0 {
		f.Params = params
	}
	return f, validateNativeParams(params)
}

type imageOutput struct {
	response    string
	format      string
	compression int
}

func (f imageFields) output() (imageOutput, error) {
	o := imageOutput{response: f.ResponseFormat, format: f.OutputFormat, compression: 100}
	if o.response == "" {
		o.response = "b64_json"
	}
	if o.format == "" {
		o.format = "png"
		_, legacy := imageModels[f.Model]
		if _, explicit := f.Params["output_format"]; explicit || (f.Model != "" && !legacy) {
			o.format = "native"
		}
	}
	switch {
	case f.N != nil && *f.N != 1:
		return o, errors.New("n must be 1.")
	case f.Stream || f.PartialImages != 0:
		return o, errors.New("Only non-streaming image responses are supported.")
	case o.response != "b64_json" && o.response != "url":
		return o, errors.New("response_format must be b64_json or url.")
	case o.format != "png" && o.format != "jpeg" && o.format != "native":
		return o, errors.New("Top-level output_format must be png, jpeg, or native. To request model-supported WebP, GIF, or SVG, use params.output_format and native delivery.")
	}
	requested, _ := f.Params["output_format"].(string)
	if o.format != "native" && (strings.EqualFold(requested, "svg") || strings.EqualFold(requested, "gif")) {
		return o, errors.New("For native GIF/SVG output, omit top-level output_format or set it to native to preserve the original artifact.")
	}
	if f.OutputCompression != nil {
		if o.format != "jpeg" || *f.OutputCompression < 0 || *f.OutputCompression > 100 {
			return o, errors.New("output_compression requires jpeg and must be an integer from 0 to 100.")
		}
		o.compression = *f.OutputCompression
	}
	return o, nil
}

var imageValidationSlots = make(chan struct{}, 2)

// Multipart fields use the same types and validation as JSON generation requests.
func readImageEdit(w http.ResponseWriter, r *http.Request) (imageFields, []byte, error) {
	var f imageFields
	r.Body = http.MaxBytesReader(w, r.Body, maxMediaRequest)
	mr, err := r.MultipartReader()
	if err != nil {
		return f, nil, errors.New("Image edits require multipart/form-data.")
	}
	fields := make(map[string]any)
	var uploaded []VideoMedia
	var total, textBytes int
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return f, nil, errors.New("Invalid or oversized multipart request.")
		}
		name := part.FormName()
		if len(name) == 0 || len(name) > maxNativeKeyBytes {
			return f, nil, errors.New("Image edit field names must contain 1–256 bytes.")
		}
		if part.FileName() != "" {
			role := strings.TrimSuffix(name, "[]")
			if !mediaRole.MatchString(role) || role == "params" || role == "medias" {
				return f, nil, errors.New("Use a valid media role as the file field name.")
			}
			data, err := io.ReadAll(io.LimitReader(part, maxMediaFile+1))
			total += len(data)
			if err != nil || len(data) == 0 || len(data) > maxMediaFile || total > maxMediaTotal || len(uploaded) >= maxMediaCount {
				return f, nil, errors.New("Media exceed the file, count, or total size limit.")
			}
			uploaded = append(uploaded, VideoMedia{Role: role, Data: data})
			continue
		}
		if _, seen := fields[name]; seen {
			return f, nil, errors.New("Duplicate image edit field.")
		}
		if len(fields) >= maxNativeFormFields {
			return f, nil, errors.New("Too many image edit fields.")
		}
		raw, err := io.ReadAll(io.LimitReader(part, 128<<10))
		textBytes += len(raw)
		if err != nil || len(raw) >= 128<<10 || textBytes > maxNativeFormText {
			return f, nil, errors.New("Image edit field is too large.")
		}
		v := string(raw)
		switch name {
		case "model", "prompt", "size", "quality", "background", "output_format", "response_format", "user":
			fields[name] = v
		case "params":
			fields[name], err = decodeNativeJSON(strings.NewReader(v))
		default:
			fields[name], err = parseNativeFormField(v)
		}
		if err != nil {
			return f, nil, err
		}
	}
	f, err = parseImageFields(fields)
	if err != nil {
		return f, nil, err
	}
	recordRequest(r, fields, uploaded)
	// Preserve the original single-image payload and idempotency digest.
	// Native multi-reference requests retain the submitted file order.
	if len(f.Medias) == 0 && len(uploaded) == 1 && uploaded[0].Role == "image" && len(uploaded[0].Data) <= maxImage && imageSuffix(uploaded[0].Data) != "" {
		return f, uploaded[0].Data, nil
	}
	f.Medias = append(f.Medias, uploaded...)
	if len(f.Medias) == 0 {
		return f, nil, errors.New("A media file is required for edits.")
	}
	return f, nil, nil
}

// Check complete rasters before reserving or uploading. JSON media references
// and multipart references share the same decoding and memory bounds.
func validateImageReferences(r *http.Request, reference []byte, medias []VideoMedia) error {
	refs := append([]VideoMedia(nil), medias...)
	if len(reference) != 0 {
		refs = append(refs, VideoMedia{Role: "image", Data: reference})
	}
	if err := validateVideoMedias(refs); err != nil {
		return err
	}
	if len(refs) == 0 {
		return nil
	}
	select {
	case imageValidationSlots <- struct{}{}:
		defer func() { <-imageValidationSlots }()
	case <-r.Context().Done():
		return r.Context().Err()
	}
	if len(reference) != 0 {
		if _, _, err := imageConfig(bytes.NewReader(reference)); err != nil {
			return errors.New("Upload a valid PNG, JPEG, or WebP image within the supported dimensions.")
		}
		if _, _, err := image.Decode(bytes.NewReader(reference)); err != nil {
			return errors.New("The reference image could not be decoded.")
		}
	}
	for _, ref := range medias {
		info, err := mediaTypeOf(ref.Data)
		if err != nil {
			return err
		}
		if info.Kind == "image" {
			if _, err := imageAssetType(bytes.NewReader(ref.Data)); err != nil {
				return errors.New("The reference image could not be decoded.")
			}
		}
	}
	return nil
}

func (g *gateway) createImage(w http.ResponseWriter, r *http.Request, p project) {
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || ct != "application/json" {
		apiError(w, 400, "invalid_request_error", "Image generations require application/json.")
		return
	}
	fields, err := decodeNativeJSON(http.MaxBytesReader(w, r.Body, maxMediaRequest))
	if err != nil {
		apiError(w, 400, "invalid_request_error", "Invalid or oversized image generation JSON.")
		return
	}
	f, err := parseImageFields(fields)
	if err != nil {
		apiError(w, 400, "invalid_request_error", err.Error())
		return
	}
	recordRequest(r, fields, nil)
	g.respondImage(w, r, p, f, nil)
}

func (g *gateway) editImage(w http.ResponseWriter, r *http.Request, p project) {
	f, ref, err := readImageEdit(w, r)
	if err != nil {
		apiError(w, 400, "invalid_request_error", err.Error())
		return
	}
	g.respondImage(w, r, p, f, ref)
}

func (g *gateway) respondImage(w http.ResponseWriter, r *http.Request, p project, f imageFields, ref []byte) {
	strict, err := unlimitedOnly(r.Header)
	if err != nil {
		apiError(w, 400, "invalid_billing_mode", err.Error())
		return
	}
	o, err := f.output()
	if err != nil {
		apiError(w, 400, "invalid_request_error", err.Error())
		return
	}
	in := imageInput{Model: f.Model, Prompt: f.Prompt, Size: f.Size, NativeSize: f.NativeSize, Quality: f.Quality, Background: f.Background, Reference: ref, Medias: f.Medias, Params: f.Params, UnlimitedOnly: strict}
	if err := in.validate(); err != nil {
		apiError(w, 400, "invalid_request_error", err.Error())
		return
	}
	if err := validateImageReferences(r, ref, in.Medias); err != nil {
		apiError(w, 400, "invalid_request_error", err.Error())
		return
	}
	idem := r.Header.Get("Idempotency-Key")
	if len(r.Header.Values("Idempotency-Key")) > 1 || len(idem) > 200 || strings.ContainsAny(idem, "\r\n") {
		apiError(w, 400, "invalid_request_error", "Invalid Idempotency-Key.")
		return
	}
	j, err := g.generateImage(r.Context(), p, in, idem)
	if strict && g.rejectUnavailableUnlimited(w, r, in.Model, err) {
		return
	}
	if j.ID != "" {
		w.Header().Set("X-Request-ID", j.ID)
		if err != nil {
			w.Header().Set("x-should-retry", "false")
		}
	}
	if err != nil {
		writeImageJobError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	if o.response == "url" {
		link, err := g.imageResponseURL(r, j, o)
		if err != nil {
			archiveResponseError(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"created": j.CreatedAt, "data": []map[string]string{{"url": link}}})
		return
	}
	g.writeImageAsset(w, r, j, o)
}

// Reject invalid and oversized rasters before decoding their full pixel buffer.
func imageConfig(r io.Reader) (image.Config, string, error) {
	c, format, err := image.DecodeConfig(r)
	if err != nil || (format != "png" && format != "jpeg" && format != "webp") || c.Width <= 0 || c.Height <= 0 || c.Width > maxImageSide || c.Height > maxImageSide || int64(c.Width)*int64(c.Height) > 4096*4096 {
		return image.Config{}, "", errors.New("invalid or oversized image")
	}
	return c, format, nil
}
