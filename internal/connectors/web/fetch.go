package web

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mtariq99/retrievion/internal/consts"
	"github.com/mtariq99/retrievion/internal/errs"
	"golang.org/x/net/html/charset"
)

type WebPage struct {
	Snapshot    *Snapshot
	ContentHash string
	Status      int
}

type Fetcher struct {
	client    *http.Client
	MaxBytes  int64
	UserAgent string
}

func NewFetcher() *Fetcher {
	return &Fetcher{
		client:    NewSafeClient(30*time.Second, 5, false),
		MaxBytes:  consts.DefaultMaxBytes,
		UserAgent: consts.DefaultUserAgent,
	}
}

func ValidateURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errs.ErrInvalidURL, err)
	}
	if err := validateScheme(u.Scheme); err != nil {
		return nil, fmt.Errorf("%w: %v", errs.ErrInvalidURL, err)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%w: missing host", errs.ErrInvalidURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: user info not allowed", errs.ErrInvalidURL)
	}
	u.Fragment = ""
	return u, nil
}

func (f *Fetcher) Fetch(ctx context.Context, raw string) (*WebPage, error) {
	u, err := ValidateURL(raw)
	if err != nil {
		return nil, err // keep the wrapped errs.ErrInvalidURL so errors.Is still works
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errs.ErrInvalidURL, err)
	}
	req.Header.Set("User-Agent", f.UserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml;q=0.9,*/*;q=0.1")

	resp, err := f.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %d", errs.ErrUpstreamStatus, resp.StatusCode)
	}
	contentType := resp.Header.Get("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(contentType)
	if mediaType != "text/html" && mediaType != "application/xhtml+xml" {
		return nil, fmt.Errorf("%w: %q", errs.ErrNotHTML, mediaType)
	}

	// The body can only be read once, so read it into memory here and use `body` below.
	body, err := io.ReadAll(io.LimitReader(resp.Body, f.MaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	if int64(len(body)) > f.MaxBytes {
		return nil, errs.ErrTooLarge
	}
	if len(body) == 0 {
		return nil, errs.ErrNoContent
	}

	utf8r, err := charset.NewReader(bytes.NewReader(body), contentType)
	if err != nil {
		return nil, fmt.Errorf("decode charset: %w", err)
	}
	ext, err := Extract(utf8r)
	if err != nil {
		return nil, fmt.Errorf("extract text: %w", err)
	}
	if len(ext.Sections) == 0 {
		return nil, errs.ErrNoContent
	}
	if ext.Title == "" {
		ext.Title = u.Host + u.Path
	}
	return &WebPage{
		Status:      resp.StatusCode,
		ContentHash: ContentHash(ext),
		Snapshot: &Snapshot{
			URL:       u.String(),
			FinalURL:  resp.Request.URL.String(),
			Title:     ext.Title,
			FetchedAt: time.Now().UTC(),
			Sections:  ext.Sections,
		},
	}, nil
}
