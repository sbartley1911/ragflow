package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"ragflow/internal/server/config"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestS3StorageAddressingStyle(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	for _, test := range []struct {
		name        string
		style       string
		wantErr     bool
		checkShape  bool
		wantPathURL bool
	}{
		{name: "path", style: "path", checkShape: true, wantPathURL: true},
		{name: "PATH", style: "PATH", checkShape: true, wantPathURL: true},
		{name: " path ", style: " path ", checkShape: true, wantPathURL: true},
		{name: "virtual", style: "virtual", checkShape: true, wantPathURL: false},
		{name: "empty", style: ""},
		{name: "auto", style: "auto"},
		{name: "bogus", style: "bogus", wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.wantErr {
				assertInvalidAddressingStyle(t, test.style)
				return
			}

			if !test.checkShape {
				storage, err := NewS3Storage(t.Context(), config.S3Config{
					AccessKey:       "access",
					SecretKey:       "secret",
					Region:          "us-east-1",
					AddressingStyle: test.style,
				})
				if err != nil {
					t.Fatal(err)
				}
				if storage.client.Options().UsePathStyle {
					t.Fatalf("UsePathStyle = true, want SDK default (unset/false) for %q", test.style)
				}
				return
			}

			endpoint, client, rec, cleanup := startAddressingProbeServer(t)
			defer cleanup()

			storage, err := NewS3Storage(t.Context(), config.S3Config{
				AccessKey:       "access",
				SecretKey:       "secret",
				Region:          "us-east-1",
				EndpointURL:     endpoint,
				AddressingStyle: test.style,
			})
			if err != nil {
				t.Fatal(err)
			}
			attachProbeClient(storage, client)

			_, _ = storage.client.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: aws.String("kb01"),
				Key:    aws.String("obj"),
				Body:   bytes.NewReader([]byte("x")),
			})
			assertRequestShape(t, rec, endpoint, test.wantPathURL)
			if test.wantPathURL != storage.client.Options().UsePathStyle {
				t.Fatalf("UsePathStyle = %v, want %v", storage.client.Options().UsePathStyle, test.wantPathURL)
			}
		})
	}
}

func TestS3AddressingStyleFromParsedConfig(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	// Values the parser emits (see TestParseS3ConfigAddressingStyle): omitted
	// key → "path"; explicit empty → ""; auto/path/virtual kept as written.
	for _, test := range []struct {
		name        string
		parsed      string
		wantPath    *bool
		checkShape  bool
		wantPathURL bool
	}{
		{name: "omitted parses as path", parsed: "path", wantPath: boolPtr(true), checkShape: true, wantPathURL: true},
		{name: "explicit empty", parsed: "", checkShape: true, wantPathURL: false},
		{name: "auto", parsed: "auto", checkShape: true, wantPathURL: false},
		{name: "path", parsed: "path", wantPath: boolPtr(true), checkShape: true, wantPathURL: true},
		{name: "virtual", parsed: "virtual", wantPath: boolPtr(false), checkShape: true, wantPathURL: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			endpoint, client, rec, cleanup := startAddressingProbeServer(t)
			defer cleanup()

			st, err := NewS3Storage(t.Context(), config.S3Config{
				AccessKey:       "access",
				SecretKey:       "secret",
				Region:          "us-east-1",
				EndpointURL:     endpoint,
				AddressingStyle: test.parsed,
			})
			if err != nil {
				t.Fatal(err)
			}
			gotPath := st.client.Options().UsePathStyle
			if test.wantPath != nil && gotPath != *test.wantPath {
				t.Fatalf("UsePathStyle = %v, want %v", gotPath, *test.wantPath)
			}
			if test.wantPath == nil && gotPath {
				t.Fatalf("UsePathStyle = true, want SDK default (unset/false) for parsed %q", test.parsed)
			}

			attachProbeClient(st, client)
			_, _ = st.client.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: aws.String("kb01"),
				Key:    aws.String("obj"),
				Body:   bytes.NewReader([]byte("x")),
			})
			assertRequestShape(t, rec, endpoint, test.wantPathURL)
		})
	}
}

func TestS3AddressingStyleReconnectAndPresign(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	for _, test := range []struct {
		name        string
		style       string
		wantPathURL bool
	}{
		{name: "path", style: "path", wantPathURL: true},
		{name: "virtual", style: "virtual", wantPathURL: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			endpoint, client, rec, cleanup := startAddressingProbeServer(t)
			defer cleanup()

			st, err := NewS3Storage(t.Context(), config.S3Config{
				AccessKey:       "access",
				SecretKey:       "secret",
				Region:          "us-east-1",
				EndpointURL:     endpoint,
				AddressingStyle: test.style,
			})
			if err != nil {
				t.Fatal(err)
			}

			st.reconnect(t.Context())
			if st.client == nil {
				t.Fatal("client is nil after reconnect")
			}
			attachProbeClient(st, client)

			rec.host, rec.path = "", ""
			_, _ = st.client.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: aws.String("kb01"),
				Key:    aws.String("obj"),
				Body:   bytes.NewReader([]byte("x")),
			})
			assertRequestShape(t, rec, endpoint, test.wantPathURL)

			presigned, err := st.GetPresignedURL(t.Context(), "kb01", "obj", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			assertPresignShape(t, presigned, endpoint, test.wantPathURL)
		})
	}
}

func TestS3AddressingStyleCustomEndpointFallback(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	// empty/auto leave UsePathStyle unset. At a custom endpoint the Go SDK
	// default is virtual-hosted (unlike botocore, which can force path).
	for _, style := range []string{"", "auto"} {
		t.Run(fmt.Sprintf("style=%q", style), func(t *testing.T) {
			endpoint, client, rec, cleanup := startAddressingProbeServer(t)
			defer cleanup()

			st, err := NewS3Storage(t.Context(), config.S3Config{
				AccessKey:       "access",
				SecretKey:       "secret",
				Region:          "us-east-1",
				EndpointURL:     endpoint,
				AddressingStyle: style,
			})
			if err != nil {
				t.Fatal(err)
			}
			if st.client.Options().UsePathStyle {
				t.Fatal("UsePathStyle = true, want SDK default unset/false")
			}
			attachProbeClient(st, client)
			_, _ = st.client.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: aws.String("kb01"),
				Key:    aws.String("obj"),
				Body:   bytes.NewReader([]byte("x")),
			})
			assertRequestShape(t, rec, endpoint, false)
		})
	}
}

func TestInvalidAddressingStyleOmitsRawValue(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	assertInvalidAddressingStyle(t, "leak-me-not-xyzzy")
	assertInvalidAddressingStyle(t, "bogus")
}

func assertInvalidAddressingStyle(t *testing.T, style string) {
	t.Helper()
	_, err := NewS3Storage(t.Context(), config.S3Config{
		AccessKey:       "access",
		SecretKey:       "secret",
		Region:          "us-east-1",
		AddressingStyle: style,
	})
	if err == nil {
		t.Fatal("NewS3Storage error = nil, want invalid addressing_style")
	}
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("errors.Is(err, ErrInvalidConfig) = false, err = %v", err)
	}
	wrapped := fmt.Errorf("failed to create S3 storage: %w", err)
	if !errors.Is(wrapped, ErrInvalidConfig) {
		t.Fatalf("sentinel lost through factory wrap: %v", wrapped)
	}
	msg := wrapped.Error()
	if !strings.Contains(msg, "addressing_style") {
		t.Fatalf("error %q does not name field addressing_style", msg)
	}
	for _, allowed := range []string{"path", "virtual", "auto", "empty"} {
		if !strings.Contains(msg, allowed) {
			t.Fatalf("error %q does not name allowed value %q", msg, allowed)
		}
	}
	if style != "" && strings.Contains(msg, style) {
		t.Fatalf("error %q contains supplied value %q", msg, style)
	}
}

func attachProbeClient(st *S3Storage, client *http.Client) {
	st.client = s3.New(st.client.Options(), func(o *s3.Options) {
		o.HTTPClient = client
		o.RetryMaxAttempts = 1
	})
}

func assertRequestShape(t *testing.T, rec *addressingProbe, endpoint string, wantPathURL bool) {
	t.Helper()
	if rec.host == "" {
		t.Fatal("httptest server recorded no request")
	}
	endpointHost := strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
	if wantPathURL {
		if rec.host != endpointHost {
			t.Fatalf("Host = %q, want endpoint host %q", rec.host, endpointHost)
		}
		if !strings.HasPrefix(rec.path, "/kb01/") {
			t.Fatalf("URL path = %q, want prefix /kb01/", rec.path)
		}
	} else {
		if !strings.HasPrefix(rec.host, "kb01.") {
			t.Fatalf("Host = %q, want prefix kb01.", rec.host)
		}
	}
}

func assertPresignShape(t *testing.T, raw, endpoint string, wantPathURL bool) {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse presign URL %q: %v", raw, err)
	}
	endpointHost := strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
	if wantPathURL {
		if u.Host != endpointHost {
			t.Fatalf("presign Host = %q, want %q", u.Host, endpointHost)
		}
		if !strings.HasPrefix(u.Path, "/kb01/") {
			t.Fatalf("presign path = %q, want prefix /kb01/", u.Path)
		}
	} else {
		if !strings.HasPrefix(u.Host, "kb01.") {
			t.Fatalf("presign Host = %q, want prefix kb01.", u.Host)
		}
		if strings.HasPrefix(u.Path, "/kb01/") {
			t.Fatalf("presign path = %q, virtual should not prefix /kb01/", u.Path)
		}
	}
}

func boolPtr(v bool) *bool { return &v }

type addressingProbe struct {
	host string
	path string
}

func startAddressingProbeServer(t *testing.T) (endpoint string, client *http.Client, rec *addressingProbe, cleanup func()) {
	t.Helper()
	rec = &addressingProbe{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.host = r.Host
		rec.path = r.URL.Path
		w.Header().Set("ETag", `"x"`)
		w.WriteHeader(http.StatusOK)
	}))
	hostPort := server.Listener.Addr().String()
	_, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	endpointHost := net.JoinHostPort("s3.example.test", port)
	endpoint = "http://" + endpointHost
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", hostPort)
		},
	}
	client = &http.Client{Transport: transport}
	return endpoint, client, rec, server.Close
}
