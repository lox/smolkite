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

// The guest SDK uses placeholder credentials. Only the host can sign requests.
func registerGarage(mux *http.ServeMux, home, addr string) error {
	data, err := os.ReadFile(filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), "garage.json"))
	if err != nil {
		return err
	}
	var key aws.Credentials
	if err := json.Unmarshal(data, &key); err != nil || !key.HasKeys() {
		return errors.New("invalid Garage credential")
	}
	proxy := httputil.ReverseProxy{
		Rewrite: func(p *httputil.ProxyRequest) {
			p.SetURL(&url.URL{Scheme: "http", Host: addr})
			p.Out.Header.Del("Authorization")
			p.Out.Header.Del("Cookie")
			p.Out.Header.Del("X-Amz-Security-Token")
		},
	}
	signer := v4.NewSigner()
	digest := regexp.MustCompile(`^[a-f0-9]{64}$`)
	mux.HandleFunc("/jobs/{job}/smolkite-cache/{id}", func(w http.ResponseWriter, r *http.Request) {
		scope, base := cacheScope(home, r.PathValue("job"))
		id := r.PathValue("id")
		if scope == "" || !digest.MatchString(id) {
			http.NotFound(w, r)
			return
		}
		r.URL.Path = "/smolkite-cache/" + scope + "/" + id
		r.URL.RawPath = ""
		// The agent refreshes retention by copying a blob onto itself. Never
		// sign a guest-selected source key, even for a multipart copy.
		copySource := r.Header.Values("X-Amz-Copy-Source")
		if copySource != nil {
			if r.Method != "PUT" || len(copySource) != 1 || copySource[0] != "smolkite-cache/"+id {
				http.NotFound(w, r)
				return
			}
			r.Header.Set("X-Amz-Copy-Source", r.URL.Path[1:])
		}
		transport := &garageTransport{key: key, signer: signer}
		if scope != base && (r.Method == "GET" || r.Method == "HEAD" || copySource != nil) {
			transport.fallback = "/smolkite-cache/" + base + "/" + id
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
		p := proxy
		p.Transport = transport
		p.ServeHTTP(w, r)
	})
	return nil
}

type garageTransport struct {
	key      aws.Credentials
	signer   *v4.Signer
	fallback string
}

func (t *garageTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.signed(r)
	if err != nil || resp.StatusCode != http.StatusNotFound || t.fallback == "" {
		return resp, err
	}
	resp.Body.Close()
	r = r.Clone(r.Context())
	if r.Method == "PUT" {
		// A fallback may change the source, never the write destination.
		r.Header.Set("X-Amz-Copy-Source", t.fallback[1:])
	} else {
		r.URL.Path = t.fallback
	}
	r.Body = nil
	return t.signed(r)
}

func (t *garageTransport) signed(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if err := t.signer.SignHTTP(r.Context(), t.key, r, r.Header.Get("X-Amz-Content-Sha256"), "s3", "garage", time.Now()); err != nil {
		return nil, err
	}
	return http.DefaultTransport.RoundTrip(r)
}
