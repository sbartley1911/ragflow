package storage

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
				_, err := NewS3Storage(t.Context(), config.S3Config{
					AccessKey:       "access",
					SecretKey:       "secret",
					Region:          "us-east-1",
					AddressingStyle: test.style,
				})
				if err == nil {
					t.Fatal("NewS3Storage error = nil, want invalid addressing_style")
				}
				msg := err.Error()
				if !strings.Contains(msg, "addressing_style") {
					t.Fatalf("error %q does not name field addressing_style", msg)
				}
				for _, allowed := range []string{"path", "virtual", "auto"} {
					if !strings.Contains(msg, allowed) {
						t.Fatalf("error %q does not name allowed value %q", msg, allowed)
					}
				}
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
			storage.client = s3.New(storage.client.Options(), func(o *s3.Options) {
				o.HTTPClient = client
				o.RetryMaxAttempts = 1
			})

			_, _ = storage.client.PutObject(t.Context(), &s3.PutObjectInput{
				Bucket: aws.String("kb01"),
				Key:    aws.String("obj"),
				Body:   bytes.NewReader([]byte("x")),
			})
			if rec.host == "" {
				t.Fatal("httptest server recorded no request")
			}

			endpointHost := strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
			if test.wantPathURL {
				if rec.host != endpointHost {
					t.Fatalf("Host = %q, want endpoint host %q", rec.host, endpointHost)
				}
				if !strings.HasPrefix(rec.path, "/kb01/") {
					t.Fatalf("URL path = %q, want prefix /kb01/", rec.path)
				}
				if !storage.client.Options().UsePathStyle {
					t.Fatal("UsePathStyle = false, want true for path")
				}
			} else {
				if !strings.HasPrefix(rec.host, "kb01.") {
					t.Fatalf("Host = %q, want prefix kb01.", rec.host)
				}
				if storage.client.Options().UsePathStyle {
					t.Fatal("UsePathStyle = true, want false for virtual")
				}
			}
		})
	}
}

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
