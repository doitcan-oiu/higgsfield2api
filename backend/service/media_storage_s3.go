package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// Share transport connections, never credentials. The signer receives only
// the immutable profile of this artifact. Disabling redirects prevents an
// endpoint from redirecting signed requests or media bodies to another host.
var mediaObjectHTTP = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DisableCompression = true
	tr.ResponseHeaderTimeout = 90 * time.Second
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}()

func mediaS3Client(p mediaStorageProfile) *s3.Client {
	return s3.New(s3.Options{
		BaseEndpoint: aws.String(p.Endpoint), Region: p.Region, UsePathStyle: p.PathStyle,
		Credentials: credentials.NewStaticCredentialsProvider(p.AccessKey, p.SecretKey, ""),
		HTTPClient:  mediaObjectHTTP, RetryMaxAttempts: 2,
		// Many compatible services do not implement optional AWS streaming
		// checksum trailers. PUT still uses Signature V4 and a known file size.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	})
}

func mediaObjectError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// SDK/HTTP errors can include endpoints or object identifiers. Only the
	// HTTP status belongs in operational errors returned to the gateway.
	var status interface{ HTTPStatusCode() int }
	if errors.As(err, &status) {
		if status.HTTPStatusCode() == http.StatusNotFound {
			return fs.ErrNotExist
		}
		return fmt.Errorf("object storage returned HTTP %d", status.HTTPStatusCode())
	}
	return errors.New("object storage request failed")
}

func putS3Media(ctx context.Context, profile mediaStorageProfile, key string, body io.ReadSeeker, typ string, size int64) error {
	input := &s3.PutObjectInput{
		Bucket: aws.String(profile.Bucket), Key: aws.String(key), Body: body,
		ContentType: aws.String(typ), ContentLength: aws.Int64(size),
	}
	if typ == "image/svg+xml" || typ == "application/zip" {
		input.ContentDisposition = aws.String("attachment")
	}
	_, err := mediaS3Client(profile).PutObject(ctx, input)
	if err != nil {
		return mediaObjectError(ctx, err)
	}
	return nil
}

func openS3Media(ctx context.Context, profile mediaStorageProfile, key, typ, method, byteRange string) (*http.Response, error) {
	client := mediaS3Client(profile)
	in := &s3.GetObjectInput{Bucket: aws.String(profile.Bucket), Key: aws.String(key)}
	// HEAD supplies metadata for HEAD requests and for 416 responses (a
	// number of S3 implementations omit the object size on a failed GET).
	head := func() (*http.Response, error) {
		meta, err := client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: in.Bucket, Key: in.Key})
		if err != nil {
			return nil, mediaObjectError(ctx, err)
		}
		if meta.ContentLength == nil || *meta.ContentLength < 0 {
			return nil, errors.New("object storage returned no object length")
		}
		res, _ := mediaResponse(typ, byteRange, *meta.ContentLength, aws.ToTime(meta.LastModified), aws.ToString(meta.ETag))
		if method != http.MethodHead && res.StatusCode != http.StatusRequestedRangeNotSatisfiable {
			return nil, errors.New("object storage rejected a satisfiable range")
		}
		return res, nil
	}
	if method == http.MethodHead {
		return head()
	}
	if byteRange != "" {
		if _, _, valid := mediaByteWindow(byteRange, math.MaxInt64); !valid {
			return head()
		}
		in.Range = aws.String(strings.TrimSpace(byteRange))
	}
	// A satisfiable range should cost just one GET, including when a video
	// player seeks repeatedly. The response carries the complete file size.
	out, err := client.GetObject(ctx, in)
	if err != nil {
		var status interface{ HTTPStatusCode() int }
		if byteRange != "" && errors.As(err, &status) && status.HTTPStatusCode() == http.StatusRequestedRangeNotSatisfiable {
			return head()
		}
		return nil, mediaObjectError(ctx, err)
	}
	if out.ContentLength == nil || *out.ContentLength < 0 {
		out.Body.Close()
		return nil, errors.New("object storage returned no object length")
	}
	size := *out.ContentLength
	if byteRange != "" {
		_, total, _ := strings.Cut(aws.ToString(out.ContentRange), "/")
		size, err = strconv.ParseInt(total, 10, 64)
		if err != nil || size <= 0 {
			out.Body.Close()
			return nil, errors.New("object storage returned no range total")
		}
	}
	res, _ := mediaResponse(typ, byteRange, size, aws.ToTime(out.LastModified), aws.ToString(out.ETag))
	if *out.ContentLength != res.ContentLength || aws.ToString(out.ContentRange) != res.Header.Get("Content-Range") {
		out.Body.Close()
		return nil, errors.New("object storage returned an inconsistent byte range")
	}
	res.Body = out.Body
	return res, nil
}
