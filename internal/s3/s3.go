// Package s3: minimal S3 client and encryption of backups.
package s3

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// S3: minimal client (V4 signature) for S3-compatible storage
// (AWS, Scaleway, Backblaze B2, MinIO, Garage…).
type S3 struct {
	Endpoint  string // https://s3.fr-par.scw.cloud
	Region    string // fr-par (default us-east-1)
	Bucket    string
	AccessKey string
	SecretKey string
	PathStyle bool // https://endpoint/bucket/key instead of https://bucket.endpoint/key
}

// client: no limit on the total duration (archives can be large), but a silent server is
// given up on. A redirect is an error: the signature is only valid for the original
// address.
var client = &http.Client{
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 5 * time.Minute,
		IdleConnTimeout:       time.Minute,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func (s *S3) objectURL(key string, q url.Values) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSuffix(s.Endpoint, "/"))
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid S3 address: %q", s.Endpoint)
	}
	escaped := escapePath(key)
	if s.PathStyle {
		u.Path = "/" + s.Bucket + "/" + escaped
		u.RawPath = u.Path
	} else {
		u.Host = s.Bucket + "." + u.Host
		u.Path = "/" + escaped
		u.RawPath = u.Path
	}
	if q != nil {
		u.RawQuery = canonicalQuery(q)
	}
	return u, nil
}

func escapePath(key string) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = uriEncode(p)
	}
	return strings.Join(parts, "/")
}

// uriEncode: RFC 3986 encoding required by SigV4.
func uriEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		for _, v := range q[k] {
			parts = append(parts, uriEncode(k)+"="+uriEncode(v))
		}
	}
	return strings.Join(parts, "&")
}

func hmacSHA(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// sign sets the SigV4 headers (unsigned payload: UNSIGNED-PAYLOAD).
func (s *S3) sign(req *http.Request) {
	region := s.Region
	if region == "" {
		region = "us-east-1"
	}
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", "UNSIGNED-PAYLOAD")
	req.Header.Set("host", req.URL.Host)
	signed := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	var canonHeaders strings.Builder
	for _, h := range signed {
		canonHeaders.WriteString(h + ":" + strings.TrimSpace(req.Header.Get(h)) + "\n")
	}
	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	canon := strings.Join([]string{req.Method, path, req.URL.RawQuery, canonHeaders.String(), strings.Join(signed, ";"), "UNSIGNED-PAYLOAD"}, "\n")
	scope := day + "/" + region + "/s3/aws4_request"
	h := sha256.Sum256([]byte(canon))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(h[:])
	k := hmacSHA([]byte("AWS4"+s.SecretKey), day)
	k = hmacSHA(k, region)
	k = hmacSHA(k, "s3")
	k = hmacSHA(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA(k, toSign))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", s.AccessKey, scope, strings.Join(signed, ";"), sig))
}

func (s *S3) do(ctx context.Context, method, key string, q url.Values, body io.Reader, size int64) (*http.Response, error) {
	u, err := s.objectURL(key, q)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.URL = u
	if body != nil {
		req.ContentLength = size
	}
	s.sign(req)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var e struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		}
		if xml.Unmarshal(b, &e) == nil && e.Code != "" {
			return nil, fmt.Errorf("S3: %s (%s)", e.Message, e.Code)
		}
		return nil, fmt.Errorf("S3 responds %s", resp.Status)
	}
	return resp, nil
}

const (
	singleMax = 512 << 20 // beyond it: multipart upload
	partMin   = 64 << 20
)

// PutFile uploads a file of any size.
func (s *S3) PutFile(ctx context.Context, key, path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if st.Size() > singleMax {
		return st.Size(), s.putParts(ctx, key, f, st.Size(), max(partMin, st.Size()/9000+1))
	}
	resp, err := s.do(ctx, "PUT", key, nil, f, st.Size())
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return st.Size(), nil
}

func (s *S3) putParts(ctx context.Context, key string, f io.ReaderAt, size, part int64) (err error) {
	resp, err := s.do(ctx, "POST", key, url.Values{"uploads": {""}}, nil, 0)
	if err != nil {
		return err
	}
	var init struct {
		ID string `xml:"UploadId"`
	}
	err = xml.NewDecoder(resp.Body).Decode(&init)
	resp.Body.Close()
	if err != nil {
		return err
	}
	defer func() {
		if err != nil { // the parts already uploaded would be billed
			bg, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if r, e := s.do(bg, "DELETE", key, url.Values{"uploadId": {init.ID}}, nil, 0); e == nil {
				r.Body.Close()
			}
		}
	}()
	var done strings.Builder
	done.WriteString("<CompleteMultipartUpload>")
	for n, off := 1, int64(0); off < size; n, off = n+1, off+part {
		l := min(part, size-off)
		var r *http.Response
		for try := 0; ; try++ {
			if r, err = s.do(ctx, "PUT", key, url.Values{"partNumber": {strconv.Itoa(n)}, "uploadId": {init.ID}}, io.NewSectionReader(f, off, l), l); err == nil {
				break
			}
			if try == 2 || ctx.Err() != nil {
				return err
			}
			time.Sleep(2 * time.Second)
		}
		r.Body.Close()
		fmt.Fprintf(&done, "<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", n, r.Header.Get("ETag"))
	}
	done.WriteString("</CompleteMultipartUpload>")
	r, err := s.do(ctx, "POST", key, url.Values{"uploadId": {init.ID}}, strings.NewReader(done.String()), int64(done.Len()))
	if err != nil {
		return err
	}
	defer r.Body.Close()
	// S3 may answer 200 with an error in the body.
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err == nil && strings.Contains(string(b), "<Error>") {
		err = fmt.Errorf("S3: assembling the parts was refused")
	}
	return err
}

func (s *S3) PutBytes(ctx context.Context, key string, b []byte) error {
	resp, err := s.do(ctx, "PUT", key, nil, strings.NewReader(string(b)), int64(len(b)))
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// Get returns the content of an object (to be closed).
func (s *S3) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	resp, err := s.do(ctx, "GET", key, nil, nil, 0)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (s *S3) Delete(ctx context.Context, key string) error {
	resp, err := s.do(ctx, "DELETE", key, nil, nil, 0)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}
