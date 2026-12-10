package storage

import (
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type s3RoundTripper func(*http.Request) (*http.Response, error)

func (f s3RoundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func newS3TestStorage(region string, handler s3RoundTripper) *S3Storage {
	client := s3.NewFromConfig(aws.Config{
		Region:      region,
		Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider("access", "secret", "")),
		HTTPClient:  &http.Client{Transport: handler},
	}, func(options *s3.Options) {
		options.BaseEndpoint = aws.String("https://s3.test")
		options.UsePathStyle = true
		options.RetryMaxAttempts = 1
	})
	return &S3Storage{client: client}
}

func s3Response(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestS3StoragePutCreatesBucketInResolvedRegion(t *testing.T) {
	for _, test := range []struct {
		region         string
		wantConstraint bool
	}{
		{region: "eu-west-1", wantConstraint: true},
		{region: "us-east-1", wantConstraint: false},
		{region: "auto", wantConstraint: false},
	} {
		t.Run(test.region, func(t *testing.T) {
			var createBody string
			storage := newS3TestStorage(test.region, func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodHead && req.URL.Path == "/kb01":
					return s3Response(http.StatusNotFound, `<Error><Code>NotFound</Code></Error>`), nil
				case req.Method == http.MethodPut && req.URL.Path == "/kb01":
					if req.Body != nil {
						body, err := io.ReadAll(req.Body)
						if err != nil {
							t.Fatal(err)
						}
						createBody = string(body)
					}
					return s3Response(http.StatusOK, ""), nil
				case req.Method == http.MethodPut && req.URL.Path == "/kb01/document":
					return s3Response(http.StatusOK, ""), nil
				}
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
				return nil, nil
			})

			if err := storage.Put(t.Context(), "kb01", "document", []byte("content")); err != nil {
				t.Fatal(err)
			}
			hasConstraint := strings.Contains(createBody, "<LocationConstraint>"+test.region+"</LocationConstraint>")
			if hasConstraint != test.wantConstraint {
				t.Fatalf("CreateBucket body = %q, want location constraint: %t", createBody, test.wantConstraint)
			}
		})
	}
}

func TestS3StorageHealthCreatesBucketInResolvedRegion(t *testing.T) {
	var createBody string
	storage := newS3TestStorage("ap-southeast-2", func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodHead && req.URL.Path == "/health-check-bucket":
			return s3Response(http.StatusNotFound, `<Error><Code>NotFound</Code></Error>`), nil
		case req.Method == http.MethodPut && req.URL.Path == "/health-check-bucket":
			body, err := io.ReadAll(req.Body)
			if err != nil {
				t.Fatal(err)
			}
			createBody = string(body)
			return s3Response(http.StatusOK, ""), nil
		case req.Method == http.MethodPut && req.URL.Path == "/health-check-bucket/txtxtxtxt1":
			return s3Response(http.StatusOK, ""), nil
		}
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		return nil, nil
	})

	if !storage.Health(t.Context()) {
		t.Fatal("Health() = false, want true")
	}
	if !strings.Contains(createBody, "<LocationConstraint>ap-southeast-2</LocationConstraint>") {
		t.Fatalf("CreateBucket body = %q, want ap-southeast-2 location constraint", createBody)
	}
}

func TestS3StorageRemoveBucketDeletesEmptyPhysicalBucket(t *testing.T) {
	bucketDeleted := false
	storage := newS3TestStorage("us-east-1", func(req *http.Request) (*http.Response, error) {
		switch {
		case req.Method == http.MethodHead:
			return s3Response(http.StatusOK, ""), nil
		case req.Method == http.MethodGet && req.URL.Query().Get("list-type") == "2" && !req.URL.Query().Has("versions"):
			return s3Response(http.StatusOK, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`), nil
		case req.Method == http.MethodDelete:
			if req.URL.Path != "/kb01" {
				t.Fatalf("DeleteBucket path = %q, want /kb01", req.URL.Path)
			}
			bucketDeleted = true
			return s3Response(http.StatusNoContent, ""), nil
		}
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		return nil, nil
	})
	if err := storage.RemoveBucket(t.Context(), "kb01"); err != nil {
		t.Fatal(err)
	}
	if !bucketDeleted {
		t.Fatal("RemoveBucket() did not delete the empty physical bucket")
	}
}

func TestS3StorageRemoveEmptyBucketPreservesNonemptyPhysicalBucket(t *testing.T) {
	storage := newS3TestStorage("us-east-1", func(req *http.Request) (*http.Response, error) {
		switch req.Method {
		case http.MethodHead:
			return s3Response(http.StatusOK, ""), nil
		case http.MethodDelete:
			return s3Response(http.StatusConflict, `<Error><Code>BucketNotEmpty</Code></Error>`), nil
		}
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		return nil, nil
	})
	if err := storage.RemoveEmptyBucket(t.Context(), "kb01"); err == nil {
		t.Fatal("RemoveEmptyBucket returned nil for a nonempty bucket")
	}
}

func TestS3StorageExistenceChecksDistinguishMissingFromFailure(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  int
		code    string
		missing bool
	}{
		{name: "missing", status: http.StatusNotFound, code: "NoSuchBucket", missing: true},
		{name: "unavailable", status: http.StatusInternalServerError, code: "InternalError"},
	} {
		t.Run(test.name, func(t *testing.T) {
			storage := newS3TestStorage("us-east-1", func(req *http.Request) (*http.Response, error) {
				return s3Response(test.status, `<Error><Code>`+test.code+`</Code></Error>`), nil
			})
			objectExists, objectErr := storage.ObjectExists(t.Context(), "kb01", "file")
			bucketExists, bucketErr := storage.BucketExistsWithError(t.Context(), "kb01")
			if objectExists || bucketExists {
				t.Fatal("existence check reported an existing item")
			}
			if test.missing && (objectErr != nil || bucketErr != nil) {
				t.Fatalf("missing item returned errors: object=%v bucket=%v", objectErr, bucketErr)
			}
			if !test.missing && (objectErr == nil || bucketErr == nil) {
				t.Fatalf("storage failure was treated as missing: object=%v bucket=%v", objectErr, bucketErr)
			}
		})
	}
}

func TestS3StorageRemoveEmptyBucketDeletesEmptyPhysicalBucket(t *testing.T) {
	deleted := false
	storage := newS3TestStorage("us-east-1", func(req *http.Request) (*http.Response, error) {
		switch req.Method {
		case http.MethodHead:
			return s3Response(http.StatusOK, ""), nil
		case http.MethodDelete:
			deleted = true
			return s3Response(http.StatusNoContent, ""), nil
		}
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		return nil, nil
	})
	if err := storage.RemoveEmptyBucket(t.Context(), "kb01"); err != nil {
		t.Fatal(err)
	}
	if !deleted {
		t.Fatal("RemoveEmptyBucket did not delete an empty bucket")
	}
}

func TestS3StorageRemoveEmptyBucketLogicalPrefix(t *testing.T) {
	for _, test := range []struct {
		name      string
		keyCount  int
		truncated bool
		wantErr   bool
	}{
		{name: "empty"},
		{name: "nonempty", keyCount: 1, wantErr: true},
		{name: "truncated", truncated: true, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			storage := newS3TestStorage("us-east-1", func(req *http.Request) (*http.Response, error) {
				query := req.URL.Query()
				if req.URL.Path != "/physical" || query.Has("versions") {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
				}
				switch {
				case req.Method == http.MethodHead:
					return s3Response(http.StatusOK, ""), nil
				case req.Method == http.MethodGet && query.Get("list-type") == "2":
					if query.Get("prefix") != "prefix/kb01/" || query.Get("max-keys") != "1" {
						t.Fatalf("unexpected list params: %s", req.URL)
					}
					body := fmt.Sprintf(`<ListBucketResult><KeyCount>%d</KeyCount><IsTruncated>%t</IsTruncated></ListBucketResult>`, test.keyCount, test.truncated)
					return s3Response(http.StatusOK, body), nil
				}
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
				return nil, nil
			})
			storage.bucket = "physical"
			storage.prefixPath = "prefix"
			err := storage.RemoveEmptyBucket(t.Context(), "kb01")
			if test.wantErr && (err == nil || !strings.Contains(err.Error(), "is not empty")) || !test.wantErr && err != nil {
				t.Fatalf("RemoveEmptyBucket() = %v, want not-empty error: %t", err, test.wantErr)
			}
		})
	}
}

func TestS3StorageRemoveBucketSingleBucketMode(t *testing.T) {
	const prefix = "prefix/kb01/"
	pageSizes := []int{1000, 1000, 500}
	listCalls, deleteCalls, listed, deleted := 0, 0, 0, 0
	key := func(index int) string { return fmt.Sprintf("%sobject-%04d", prefix, index) }
	storage := newS3TestStorage("us-east-1", func(req *http.Request) (*http.Response, error) {
		query := req.URL.Query()
		if req.URL.Path != "/physical" || query.Has("versions") {
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		}
		switch {
		case req.Method == http.MethodHead:
			return s3Response(http.StatusOK, ""), nil
		case req.Method == http.MethodGet && query.Get("list-type") == "2":
			if listCalls >= len(pageSizes) || query.Get("prefix") != prefix || deleteCalls != listCalls {
				t.Fatalf("unexpected list request at page %d: %s", listCalls, req.URL)
			}
			var token string
			if listCalls != 0 {
				token = fmt.Sprintf("page-%d", listCalls)
			}
			if query.Get("continuation-token") != token {
				t.Fatalf("continuation token in %s, want %q", req.URL, token)
			}
			pageSize := pageSizes[listCalls]
			listCalls++
			var body strings.Builder
			fmt.Fprintf(&body, `<ListBucketResult><IsTruncated>%t</IsTruncated>`, listCalls < len(pageSizes))
			if listCalls < len(pageSizes) {
				fmt.Fprintf(&body, `<NextContinuationToken>page-%d</NextContinuationToken>`, listCalls)
			}
			for range pageSize {
				fmt.Fprintf(&body, `<Contents><Key>%s</Key></Contents>`, key(listed))
				listed++
			}
			body.WriteString(`</ListBucketResult>`)
			return s3Response(http.StatusOK, body.String()), nil
		case req.Method == http.MethodPost && query.Has("delete"):
			var batch struct {
				Objects []struct {
					Key       string
					VersionID *string `xml:"VersionId"`
				} `xml:"Object"`
			}
			if err := xml.NewDecoder(req.Body).Decode(&batch); err != nil {
				t.Fatal(err)
			}
			if deleteCalls >= len(pageSizes) || len(batch.Objects) != pageSizes[deleteCalls] {
				t.Fatalf("DeleteObjects batch %d length = %d", deleteCalls, len(batch.Objects))
			}
			for _, object := range batch.Objects {
				if object.Key != key(deleted) || object.VersionID != nil {
					t.Fatalf("unexpected delete identifier: %+v", object)
				}
				deleted++
			}
			deleteCalls++
			return s3Response(http.StatusOK, `<DeleteResult/>`), nil
		}
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		return nil, nil
	})
	storage.bucket = "physical"
	storage.prefixPath = "prefix"
	if err := storage.RemoveBucket(t.Context(), "kb01"); err != nil {
		t.Fatal(err)
	}
	if listCalls != 3 || deleteCalls != 3 || deleted != 2500 {
		t.Fatalf("list calls = %d, delete calls = %d, deleted keys = %d; want 3, 3, 2500", listCalls, deleteCalls, deleted)
	}
}

func TestS3StorageRemoveBucketFailures(t *testing.T) {
	t.Run("batch limit", func(t *testing.T) {
		requests := 0
		storage := newS3TestStorage("us-east-1", func(req *http.Request) (*http.Response, error) {
			if !req.URL.Query().Has("delete") {
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
			}
			requests++
			return s3Response(http.StatusOK, `<DeleteResult/>`), nil
		})
		objects := make([]types.ObjectIdentifier, 1001)
		for i := range objects {
			objects[i].Key = aws.String("key")
		}
		if err := storage.deleteObjects(t.Context(), "kb01", objects); err != nil {
			t.Fatal(err)
		}
		if requests != 2 {
			t.Fatalf("DeleteObjects requests = %d, want 2", requests)
		}
	})

	for _, test := range []struct {
		name, body string
		status     int
	}{
		{"list failure", `<Error><Code>InternalError</Code></Error>`, http.StatusInternalServerError},
		{"embedded delete error", `<DeleteResult><Error><Key>a</Key><Code>AccessDenied</Code><Message>denied</Message></Error></DeleteResult>`, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			bucketDeleted := false
			storage := newS3TestStorage("us-east-1", func(req *http.Request) (*http.Response, error) {
				switch {
				case req.Method == http.MethodHead:
					return s3Response(http.StatusOK, ""), nil
				case req.Method == http.MethodGet && req.URL.Query().Get("list-type") == "2" && !req.URL.Query().Has("versions"):
					if test.name == "list failure" {
						return s3Response(test.status, test.body), nil
					}
					return s3Response(http.StatusOK, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>a</Key></Contents></ListBucketResult>`), nil
				case req.URL.Query().Has("delete"):
					return s3Response(test.status, test.body), nil
				case req.Method == http.MethodDelete:
					bucketDeleted = true
					return s3Response(http.StatusNoContent, ""), nil
				}
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
				return nil, nil
			})
			if err := storage.RemoveBucket(t.Context(), "kb01"); err == nil {
				t.Fatal("RemoveBucket() returned nil after cleanup failure")
			}
			if bucketDeleted {
				t.Fatal("RemoveBucket() deleted the physical bucket after cleanup failure")
			}
		})
	}
}

func TestS3StorageRemoveBucketHeadBucketErrors(t *testing.T) {
	for _, test := range []struct {
		name    string
		status  int
		code    string
		wantErr bool
	}{
		{"missing bucket", http.StatusNotFound, "NotFound", false},
		{"access denied", http.StatusForbidden, "AccessDenied", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			destructiveRequest := false
			storage := newS3TestStorage("us-east-1", func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodHead {
					return s3Response(test.status, `<Error><Code>`+test.code+`</Code></Error>`), nil
				}
				destructiveRequest = true
				return s3Response(http.StatusInternalServerError, ""), nil
			})
			err := storage.RemoveBucket(t.Context(), "kb01")
			if (err != nil) != test.wantErr {
				t.Fatalf("RemoveBucket() error = %v, want error: %t", err, test.wantErr)
			}
			if destructiveRequest {
				t.Fatal("RemoveBucket() performed cleanup after HeadBucket failure")
			}
		})
	}
}
