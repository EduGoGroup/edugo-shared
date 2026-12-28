package s3

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/EduGoGroup/edugo-shared/bootstrap"
	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	fakeBucket = "test-bucket"
	fakeRegion = "us-east-1"
)

// Valores inventados: solo los conoce el doble.
var fakeCreds = aws.Credentials{AccessKeyID: "test-id", SecretAccessKey: "test-signing-value"}

// verifyingS3 es un S3 de mentira que recalcula la firma de cada petición, como uno real.
// Con rewrite cambia Accept-Encoding antes de comprobarla, como Google Cloud Storage; sin él, la deja
// como llegó, como R2 y MinIO.
type verifyingS3 struct {
	accepted []string // método, ruta y el Accept-Encoding que llegó
	rejected []string
	mu       sync.Mutex
	rewrite  bool
}

func (f *verifyingS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := r.Method + " " + r.URL.Path + " " + r.Header.Get(acceptEncodingHeader)
	if f.rewrite {
		r.Header.Set(acceptEncodingHeader, "gzip(gfe)")
	}
	if !validSignature(r) {
		f.rejected = append(f.rejected, seen)
		w.WriteHeader(http.StatusForbidden)
		return
	}
	f.accepted = append(f.accepted, seen)
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
	}
}

var authorizationParts = regexp.MustCompile(`SignedHeaders=([^,]+), ?Signature=([0-9a-f]+)$`)

// validSignature vuelve a firmar la petición tal como llegó, solo con las cabeceras que dice firmar, y compara.
func validSignature(r *http.Request) bool {
	m := authorizationParts.FindStringSubmatch(r.Header.Get("Authorization"))
	at, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if m == nil || err != nil {
		return false
	}
	again := &http.Request{Method: r.Method, Host: r.Host, Header: http.Header{},
		URL: &url.URL{Scheme: "http", Host: r.Host, Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: r.URL.RawQuery}}
	for name := range strings.SplitSeq(m[1], ";") {
		if name != "host" { // la pone el firmador
			again.Header[http.CanonicalHeaderKey(name)] = r.Header.Values(name)
		}
	}
	err = v4.NewSigner().SignHTTP(r.Context(), fakeCreds, again, r.Header.Get("X-Amz-Content-Sha256"), "s3", fakeRegion, at,
		func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	return err == nil && strings.HasSuffix(again.Header.Get("Authorization"), "Signature="+m[2])
}

func newVerifyingS3(t *testing.T, rewrite bool) (*verifyingS3, bootstrap.S3Config) {
	t.Helper()
	f := &verifyingS3{rewrite: rewrite}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, bootstrap.S3Config{
		Endpoint: srv.URL, Region: fakeRegion, Bucket: fakeBucket, ForcePathStyle: true,
		AccessKeyID: fakeCreds.AccessKeyID, SecretAccessKey: fakeCreds.SecretAccessKey,
	}
}

func TestCreateClient_SignatureSurvivesARewrittenAcceptEncoding(t *testing.T) {
	cases := []struct {
		name    string
		rewrite bool
	}{
		{"the store rewrites the header, like Google Cloud Storage", true},
		{"the store leaves the header alone, like R2 and MinIO", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f, cfg := newVerifyingS3(t, c.rewrite)
			client, err := NewFactory().CreateClient(t.Context(), cfg)
			if err != nil {
				t.Fatalf("CreateClient (HeadBucket): %v", err)
			}
			if _, err := client.DeleteObject(t.Context(), &s3.DeleteObjectInput{
				Bucket: aws.String(fakeBucket), Key: aws.String("materials/a file+1.pdf"),
			}); err != nil {
				t.Errorf("DeleteObject: %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			// La cabecera se sigue enviando («identity»): sin ella, net/http pediría gzip por su cuenta.
			want := "HEAD /test-bucket identity|DELETE /test-bucket/materials/a file+1.pdf identity"
			if got := strings.Join(f.accepted, "|"); got != want || len(f.rejected) != 0 {
				t.Errorf("accepted = %q, rejected = %v; want %q and none", got, f.rejected, want)
			}
		})
	}
}

// El doble no vale de nada si acepta cualquier firma.
func TestVerifyingS3_RejectsAWrongSecret(t *testing.T) {
	f, cfg := newVerifyingS3(t, false)
	cfg.SecretAccessKey = "another-value"
	if _, err := NewFactory().CreateClient(t.Context(), cfg); err == nil {
		t.Fatal("CreateClient with a wrong secret passed: the fake does not verify signatures")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.rejected) == 0 {
		t.Error("the fake did not reject the request")
	}
}
