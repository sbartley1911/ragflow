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
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"ragflow/internal/server"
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

	// Drive YAML through server.Init → storage.Init (factory wrap at
	// storage_factory.go:104), not an injected S3Config plus a hand-built wrap.
	for _, test := range []struct {
		name        string
		styleLine   string
		wantPath    *bool
		wantPathURL bool
	}{
		{name: "omitted parses as path", styleLine: "", wantPath: boolPtr(true), wantPathURL: true},
		{name: "quoted empty", styleLine: "  addressing_style: \"\"\n", wantPathURL: false},
		{name: "auto", styleLine: "  addressing_style: auto\n", wantPathURL: false},
		{name: "path", styleLine: "  addressing_style: path\n", wantPath: boolPtr(true), wantPathURL: true},
		{name: "virtual", styleLine: "  addressing_style: virtual\n", wantPath: boolPtr(false), wantPathURL: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			endpoint, client, rec, cleanup := startAddressingProbeServer(t)
			defer cleanup()

			st := initS3FromYAML(t, fmt.Sprintf(
				"  access_key: access\n  secret_key: secret\n  region_name: us-east-1\n  endpoint_url: %q\n%s",
				endpoint, test.styleLine,
			))
			gotPath := st.client.Options().UsePathStyle
			if test.wantPath != nil && gotPath != *test.wantPath {
				t.Fatalf("UsePathStyle = %v, want %v", gotPath, *test.wantPath)
			}
			if test.wantPath == nil && gotPath {
				t.Fatalf("UsePathStyle = true, want SDK default (unset/false) for YAML %q", test.styleLine)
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

func TestInitInvalidStyleWinsOverBrokenAWSConfig(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	disableBrokenAWSSharedConfig(t)

	// Valid style with the same broken AWS config must fail for a reason that
	// is not ErrInvalidConfig, so the invalid-style case below is pinning
	// validation-before-AWS-load rather than a vacuous AWS success.
	validErr := initS3FromYAMLErr(t, "  addressing_style: path\n")
	if validErr == nil {
		t.Fatal("valid addressing_style with broken AWS config succeeded; fixture is not independently broken")
	}
	if errors.Is(validErr, ErrInvalidConfig) {
		t.Fatalf("valid style returned ErrInvalidConfig: %v", validErr)
	}

	invalidErr := initS3FromYAMLErr(t, "  addressing_style: leak-me-not-xyzzy\n")
	if invalidErr == nil {
		t.Fatal("invalid addressing_style error = nil")
	}
	if !errors.Is(invalidErr, ErrInvalidConfig) {
		t.Fatalf("invalid style with broken AWS config: %v, want ErrInvalidConfig (validation must precede AWS load)", invalidErr)
	}
	if strings.Contains(invalidErr.Error(), "leak-me-not-xyzzy") {
		t.Fatalf("error contains raw addressing_style: %v", invalidErr)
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

			original := st.client
			st.reconnect(t.Context())
			if st.client == nil {
				t.Fatal("client is nil after reconnect")
			}
			if st.client == original {
				t.Fatal("reconnect did not replace the S3 client; later checks could pass on the original")
			}
			attachProbeClient(st, client)

			rec.reset()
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

func TestS3AddressingStyleIneligibleFallsBackToPath(t *testing.T) {
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	// UsePathStyle=false (virtual / empty / auto) permits virtual hosting
	// when eligible; s3@v1.96.4 still uses a bucket path when it is not.
	// Eligible custom-host coverage is TestS3AddressingStyleCustomEndpointFallback.
	t.Run("non-dns-bucket", func(t *testing.T) {
		endpoint, client, rec, cleanup := startAddressingProbeServer(t)
		defer cleanup()

		st, err := NewS3Storage(t.Context(), config.S3Config{
			AccessKey:       "access",
			SecretKey:       "secret",
			Region:          "us-east-1",
			EndpointURL:     endpoint,
			AddressingStyle: "virtual",
		})
		if err != nil {
			t.Fatal(err)
		}
		if st.client.Options().UsePathStyle {
			t.Fatal("UsePathStyle = true, want false (virtual permits, does not force path)")
		}
		attachProbeClient(st, client)
		_, _ = st.client.PutObject(t.Context(), &s3.PutObjectInput{
			Bucket: aws.String("not_dns"),
			Key:    aws.String("obj"),
			Body:   bytes.NewReader([]byte("x")),
		})
		assertPathStyleRequest(t, rec, endpoint, "not_dns")
	})

	t.Run("ip-literal-endpoint", func(t *testing.T) {
		rec := &addressingProbe{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec.record(r.Host, r.URL.Path)
			w.Header().Set("ETag", `"x"`)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		st, err := NewS3Storage(t.Context(), config.S3Config{
			AccessKey:       "access",
			SecretKey:       "secret",
			Region:          "us-east-1",
			EndpointURL:     srv.URL,
			AddressingStyle: "virtual",
		})
		if err != nil {
			t.Fatal(err)
		}
		if st.client.Options().UsePathStyle {
			t.Fatal("UsePathStyle = true, want false (virtual permits, does not force path)")
		}
		attachProbeClient(st, srv.Client())
		_, _ = st.client.PutObject(t.Context(), &s3.PutObjectInput{
			Bucket: aws.String("kb01"),
			Key:    aws.String("obj"),
			Body:   bytes.NewReader([]byte("x")),
		})
		assertPathStyleRequest(t, rec, srv.URL, "kb01")
	})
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

func initS3FromYAML(t *testing.T, s3Body string) *S3Storage {
	t.Helper()
	err := initS3FromYAMLErr(t, s3Body)
	if err != nil {
		t.Fatal(err)
	}
	st, ok := GetStorageFactory().GetStorage().(*S3Storage)
	if !ok || st == nil {
		t.Fatalf("factory storage type %T, want *S3Storage", GetStorageFactory().GetStorage())
	}
	return st
}

func initS3FromYAMLErr(t *testing.T, s3Body string) error {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "service_conf.yaml")
	text := "general:\n  storage_engine: s3\ns3:\n" + s3Body
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := server.Init(path); err != nil {
		t.Fatalf("server.Init: %v", err)
	}
	return Init(t.Context())
}

func disableBrokenAWSSharedConfig(t *testing.T) {
	t.Helper()
	missing := t.TempDir()
	t.Setenv("AWS_PROFILE", "bug255-missing-profile")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(missing, "no-such-aws-config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(missing, "no-such-aws-creds"))
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")
}

func attachProbeClient(st *S3Storage, client *http.Client) {
	st.client = s3.New(st.client.Options(), func(o *s3.Options) {
		o.HTTPClient = client
		o.RetryMaxAttempts = 1
	})
}

func assertRequestShape(t *testing.T, rec *addressingProbe, endpoint string, wantPathURL bool) {
	t.Helper()
	host, path := rec.snapshot()
	if host == "" {
		t.Fatal("httptest server recorded no request")
	}
	endpointHost := strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
	if wantPathURL {
		if host != endpointHost {
			t.Fatalf("Host = %q, want endpoint host %q", host, endpointHost)
		}
		if !strings.HasPrefix(path, "/kb01/") {
			t.Fatalf("URL path = %q, want prefix /kb01/", path)
		}
	} else {
		if !strings.HasPrefix(host, "kb01.") {
			t.Fatalf("Host = %q, want prefix kb01.", host)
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

func assertPathStyleRequest(t *testing.T, rec *addressingProbe, endpoint, bucket string) {
	t.Helper()
	host, path := rec.snapshot()
	if host == "" {
		t.Fatal("httptest server recorded no request")
	}
	endpointHost := strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
	if host != endpointHost {
		t.Fatalf("Host = %q, want path-style endpoint host %q (SDK fallback for ineligible virtual hosting)", host, endpointHost)
	}
	wantPrefix := "/" + bucket + "/"
	if !strings.HasPrefix(path, wantPrefix) {
		t.Fatalf("URL path = %q, want prefix %s", path, wantPrefix)
	}
}

func boolPtr(v bool) *bool { return &v }

// addressingProbe records the last httptest request's host and path.
// Handler writes (server goroutine) and test reads share these fields;
// an HTTP response on the loopback socket is not a Go happens-before
// edge. record/snapshot/reset take the same mutex so every server that
// uses the type (startAddressingProbeServer and the IP-literal probe)
// is safe. See Go memory model "Happens Before" and "Synchronization"
// (Mutex): https://go.dev/ref/mem
type addressingProbe struct {
	mu   sync.Mutex
	host string
	path string
}

func (p *addressingProbe) record(host, path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.host = host
	p.path = path
}

func (p *addressingProbe) snapshot() (host, path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.host, p.path
}

func (p *addressingProbe) reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.host, p.path = "", ""
}

func startAddressingProbeServer(t *testing.T) (endpoint string, client *http.Client, rec *addressingProbe, cleanup func()) {
	t.Helper()
	rec = &addressingProbe{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.record(r.Host, r.URL.Path)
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
