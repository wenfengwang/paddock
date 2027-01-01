// SPDX-License-Identifier: Apache-2.0

package paddock

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"net/http"
)

// CreateVersionRequest is a template's next version.
type CreateVersionRequest struct {
	// Bundle is the gzip tar that paddock templates create builds from a
	// template directory.
	Bundle []byte
	// Message says what changed, in at most 16 KiB. The agents made from an
	// earlier version read it.
	Message string
}

// CreateVersion uploads a bundle as the template's next version. A version
// declares the names of the secrets an agent of it must give and holds no
// value. A bundle whose digest equals the latest version's returns that
// version with Created false.
func (h *Templates) CreateVersion(ctx context.Context, name string, req CreateVersionRequest, opts ...WriteOption) (*CreateVersionResponse, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	part, err := mw.CreateFormFile("bundle", "bundle.tar.gz")
	if err == nil {
		_, err = part.Write(req.Bundle)
	}
	if req.Message != "" {
		err = errors.Join(err, mw.WriteField("message", req.Message))
	}
	if err := errors.Join(err, mw.Close()); err != nil {
		return nil, err
	}
	return call[CreateVersionResponse](ctx, h.t, request{method: http.MethodPost, path: h.at("{name}/versions", name), body: buf.Bytes(),
		contentType: mw.FormDataContentType(), long: true, write: collectWrite(opts)}, nil)
}

// ReadFile returns the bytes of a file of a version, by its path in the
// version, such as paddock.yaml.
func (h *Templates) ReadFile(ctx context.Context, name string, version int64, path string) ([]byte, error) {
	return readBytes(ctx, h.t, h.at("{name}/versions/{version}/definition", name, version).file(path))
}
