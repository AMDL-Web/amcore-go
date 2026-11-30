package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type helperHTTPError struct {
	status  int
	code    string
	message string
}

func (e *helperHTTPError) Error() string {
	if e.message != "" {
		return "amhelper: " + e.message
	}
	return fmt.Sprintf("amhelper: HTTP %d", e.status)
}

func helperErrorCode(err error) string {
	var he *helperHTTPError
	if errors.As(err, &he) {
		return he.code
	}
	return ""
}

func (r *Resolver) helperBaseURL(ctx context.Context) (string, error) {
	base, err := r.helperBase(ctx)
	if err != nil {
		return "", wrapError("amhelper", err)
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return "", errorf("amhelper", "internal", nil, "empty amhelper base URL")
	}
	return base, nil
}

func (r *Resolver) helperJSON(ctx context.Context, method, url string, body, out any) error {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := r.http.Do(req)
	if err != nil {
		return wrapError("amhelper", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return wrapError("amhelper", err)
	}
	if res.StatusCode/100 != 2 {
		var eb struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(raw, &eb)
		return &helperHTTPError{status: res.StatusCode, code: eb.Code, message: eb.Message}
	}
	if out != nil && len(bytes.TrimSpace(raw)) != 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return wrapError("amhelper", err)
		}
	}
	return nil
}
