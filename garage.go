package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

// The guest SDK uses placeholder credentials. Only the host can sign requests
// for the Quince bucket, and only while this worker grants the requesting job.
func registerGarage(mux *http.ServeMux, home, addr string) error {
	data, err := os.ReadFile(filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), "garage.json"))
	if err != nil {
		return err
	}
	var key aws.Credentials
	if err := json.Unmarshal(data, &key); err != nil || !key.HasKeys() {
		return errors.New("invalid Garage credential")
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(&url.URL{Scheme: "http", Host: addr})
			p.Out.Header.Del("Authorization")
			p.Out.Header.Del("Cookie")
			p.Out.Header.Del("X-Amz-Security-Token")
		},
		Transport: &garageTransport{key: key, signer: v4.NewSigner()},
	}
	digest := regexp.MustCompile(`^[a-f0-9]{64}$`)
	mux.HandleFunc("/jobs/{job}/smolkite-quince/{id}", func(w http.ResponseWriter, r *http.Request) {
		grant, err := os.ReadFile(filepath.Join(home, "cache-grant"))
		if err != nil || string(grant) != r.PathValue("job")+" 01a2958a966540bfab29a6225fbb2090" || !digest.MatchString(r.PathValue("id")) {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case "GET", "HEAD", "PUT", "POST":
		case "DELETE": // Abort an incomplete multipart upload, never delete an object.
			if r.URL.Query().Get("uploadId") == "" {
				http.NotFound(w, r)
				return
			}
		default:
			http.NotFound(w, r)
			return
		}
		r.URL.Path = "/smolkite-quince/" + r.PathValue("id")
		r.URL.RawPath = ""
		proxy.ServeHTTP(w, r)
	})
	return nil
}

type garageTransport struct {
	key    aws.Credentials
	signer *v4.Signer
}

func (t *garageTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if err := t.signer.SignHTTP(r.Context(), t.key, r, r.Header.Get("X-Amz-Content-Sha256"), "s3", "garage", time.Now()); err != nil {
		return nil, err
	}
	return http.DefaultTransport.RoundTrip(r)
}
