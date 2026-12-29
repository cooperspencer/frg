package storage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	defaultS3Region   = "us-east-1"
	defaultS3PartSize = 16 << 20  // 16 MiB per multipart upload part
	minS3PartSize     = 5 << 20   // S3 minimum multipart part size (5 MiB)
	maxS3PartSize     = 512 << 20 // upper bound for single part buffer
)

// S3Config configures an S3-compatible ObjectStore (MinIO, AWS S3, OCI Object
// Storage, Cloudflare R2, Ceph RGW, etc.).
type S3Config struct {
	Endpoint           string
	Region             string
	Bucket             string
	Prefix             string
	AccessKey          string
	SecretKey          string
	PathStyle          bool
	InsecureSkipVerify bool
	PartSizeBytes      int64
	HTTPClient         *http.Client
}

// S3Store implements ObjectStore using AWS Signature Version 4 over HTTP/HTTPS
// with zero external SDK dependencies. Large or unknown-size streams use
// multipart uploads with bounded memory and abort on failure so incomplete
// uploads never become visible.
type S3Store struct {
	endpoint  *url.URL
	region    string
	bucket    string
	prefix    string
	accessKey string
	secretKey string
	pathStyle bool
	partSize  int64
	client    *http.Client
}

// NewS3 creates an S3-compatible ObjectStore.
func NewS3(cfg S3Config) (*S3Store, error) {
	ep := strings.TrimSpace(cfg.Endpoint)
	if ep == "" {
		return nil, errors.New("s3 storage requires endpoint")
	}
	u, err := url.Parse(ep)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("s3 storage invalid endpoint %q", ep)
	}
	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" || strings.ContainsAny(bucket, "/\\ \t\r\n@?#:") {
		return nil, fmt.Errorf("s3 storage invalid bucket %q", bucket)
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = defaultS3Region
	}
	prefix := strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	if prefix != "" {
		clean, err := CleanKey(prefix)
		if err != nil {
			return nil, fmt.Errorf("s3 storage invalid prefix: %w", err)
		}
		prefix = clean
	}
	partSize := cfg.PartSizeBytes
	if partSize <= 0 {
		partSize = defaultS3PartSize
	}
	if partSize < minS3PartSize {
		partSize = minS3PartSize
	}
	if partSize > maxS3PartSize {
		partSize = maxS3PartSize
	}
	client := cfg.HTTPClient
	if client == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = 30 * time.Second
		if cfg.InsecureSkipVerify {
			tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		}
		client = &http.Client{
			Transport: tr,
			// Never follow HTTP redirects on S3 requests: prevents SSRF,
			// SigV4 signature mismatch, and Authorization header leakage.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &S3Store{
		endpoint:  u,
		region:    region,
		bucket:    bucket,
		prefix:    prefix,
		accessKey: cfg.AccessKey,
		secretKey: cfg.SecretKey,
		pathStyle: cfg.PathStyle,
		partSize:  partSize,
		client:    client,
	}, nil
}

func (s *S3Store) Backend() string { return "s3" }

func (s *S3Store) fullKey(key string) (string, error) {
	clean, err := CleanKey(key)
	if err != nil {
		return "", err
	}
	if s.prefix == "" {
		return clean, nil
	}
	return s.prefix + "/" + clean, nil
}

func (s *S3Store) fullPrefix(prefix string) (string, error) {
	clean, err := CleanPrefix(prefix)
	if err != nil {
		return "", err
	}
	if s.prefix == "" {
		return clean, nil
	}
	if clean == "" {
		return s.prefix + "/", nil
	}
	return s.prefix + "/" + clean, nil
}

func (s *S3Store) stripPrefix(full string) string {
	if s.prefix == "" {
		return full
	}
	return strings.TrimPrefix(full, s.prefix+"/")
}

func (s *S3Store) buildURL(objectKey string, query url.Values) (*url.URL, string) {
	u := *s.endpoint
	basePath := strings.TrimSuffix(u.Path, "/")
	var reqPath string
	if s.pathStyle {
		reqPath = basePath + "/" + s.bucket
		if objectKey != "" {
			reqPath += "/" + objectKey
		}
	} else {
		u.Host = s.bucket + "." + u.Host
		reqPath = basePath + "/"
		if objectKey != "" {
			reqPath = basePath + "/" + objectKey
		}
	}
	canonicalURI := s3EncodePath(reqPath)
	u.Path = reqPath
	u.RawPath = canonicalURI
	if len(query) > 0 {
		u.RawQuery = s3EncodeQuery(query)
	} else {
		u.RawQuery = ""
	}
	return &u, canonicalURI
}

func (s *S3Store) newSignedRequest(ctx context.Context, method, objectKey string, query url.Values, body io.Reader, contentLength int64, payloadHash string) (*http.Request, error) {
	u, canonicalURI := s.buildURL(objectKey, query)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	req.URL.RawPath = canonicalURI
	if contentLength >= 0 {
		req.ContentLength = contentLength
	}
	if payloadHash == "" {
		payloadHash = "UNSIGNED-PAYLOAD"
	}
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	if s.accessKey != "" || s.secretKey != "" {
		canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n", u.Host, payloadHash, amzDate)
		signedHeaders := "host;x-amz-content-sha256;x-amz-date"
		canonicalRequest := strings.Join([]string{
			method,
			canonicalURI,
			u.RawQuery,
			canonicalHeaders,
			signedHeaders,
			payloadHash,
		}, "\n")
		crHash := sha256Hex([]byte(canonicalRequest))
		scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, s.region)
		stringToSign := strings.Join([]string{
			"AWS4-HMAC-SHA256",
			amzDate,
			scope,
			crHash,
		}, "\n")
		sigKey := deriveSigV4Key(s.secretKey, dateStamp, s.region, "s3")
		signature := hex.EncodeToString(hmacSHA256(sigKey, stringToSign))
		req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
			s.accessKey, scope, signedHeaders, signature))
	}
	return req, nil
}

// Put uploads r to key. Known small streams use single PUT; larger or
// unknown-size streams exceeding one part use S3 multipart upload with bounded
// memory and automatic abort on failure.
func (s *S3Store) Put(ctx context.Context, key string, r io.Reader, size int64) (int64, error) {
	fk, err := s.fullKey(key)
	if err != nil {
		return 0, err
	}
	if size >= 0 && size <= s.partSize {
		return s.putSingle(ctx, fk, r, size)
	}
	// Read first chunk to decide between single PUT (if EOF fits in one part)
	// and streaming multipart upload.
	buf := make([]byte, s.partSize)
	n, rerr := readFullChunk(ctx, r, buf)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return 0, rerr
	}
	if errors.Is(rerr, io.EOF) {
		if size >= 0 && int64(n) != size {
			return int64(n), io.ErrUnexpectedEOF
		}
		return s.putSingleBytes(ctx, fk, buf[:n])
	}
	// Stream exceeds partSize: use multipart upload.
	uploadID, err := s.createMultipart(ctx, fk)
	if err != nil {
		return 0, err
	}
	completed := false
	defer func() {
		if !completed {
			abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			_ = s.abortMultipart(abortCtx, fk, uploadID)
		}
	}()

	var parts []completedPart
	var total int64
	partNum := 1
	for {
		etag, err := s.uploadPart(ctx, fk, uploadID, partNum, buf[:n])
		if err != nil {
			return total, err
		}
		parts = append(parts, completedPart{PartNumber: partNum, ETag: etag})
		total += int64(n)
		partNum++
		if partNum > 10000 {
			return total, errors.New("s3 multipart upload exceeded 10000 parts")
		}
		n, rerr = readFullChunk(ctx, r, buf)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return total, rerr
		}
		if n == 0 && errors.Is(rerr, io.EOF) {
			break
		}
		if errors.Is(rerr, io.EOF) {
			etag, err := s.uploadPart(ctx, fk, uploadID, partNum, buf[:n])
			if err != nil {
				return total, err
			}
			parts = append(parts, completedPart{PartNumber: partNum, ETag: etag})
			total += int64(n)
			break
		}
	}
	if size >= 0 && total != size {
		return total, io.ErrUnexpectedEOF
	}
	if err := s.completeMultipart(ctx, fk, uploadID, parts); err != nil {
		return total, err
	}
	completed = true
	return total, nil
}

func (s *S3Store) putSingle(ctx context.Context, fk string, r io.Reader, size int64) (int64, error) {
	cr := &countingReader{r: r}
	req, err := s.newSignedRequest(ctx, http.MethodPut, fk, nil, cr, size, "UNSIGNED-PAYLOAD")
	if err != nil {
		return 0, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return cr.n, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return cr.n, s3Error("PUT", fk, resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return cr.n, nil
}

func (s *S3Store) putSingleBytes(ctx context.Context, fk string, data []byte) (int64, error) {
	hash := sha256Hex(data)
	req, err := s.newSignedRequest(ctx, http.MethodPut, fk, nil, bytes.NewReader(data), int64(len(data)), hash)
	if err != nil {
		return 0, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, s3Error("PUT", fk, resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return int64(len(data)), nil
}

type initiateMultipartResult struct {
	UploadID string `xml:"UploadId"`
}

func (s *S3Store) createMultipart(ctx context.Context, fk string) (string, error) {
	q := url.Values{"uploads": {""}}
	req, err := s.newSignedRequest(ctx, http.MethodPost, fk, q, http.NoBody, 0, sha256Hex(nil))
	if err != nil {
		return "", err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", s3Error("CreateMultipartUpload", fk, resp)
	}
	var out initiateMultipartResult
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return "", fmt.Errorf("s3 create multipart decode: %w", err)
	}
	if out.UploadID == "" {
		return "", errors.New("s3 create multipart returned empty UploadId")
	}
	return out.UploadID, nil
}

func (s *S3Store) uploadPart(ctx context.Context, fk, uploadID string, partNumber int, data []byte) (string, error) {
	q := url.Values{
		"partNumber": {strconv.Itoa(partNumber)},
		"uploadId":   {uploadID},
	}
	hash := sha256Hex(data)
	req, err := s.newSignedRequest(ctx, http.MethodPut, fk, q, bytes.NewReader(data), int64(len(data)), hash)
	if err != nil {
		return "", err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", s3Error("UploadPart", fk, resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return "", fmt.Errorf("s3 upload part %d returned empty ETag", partNumber)
	}
	return etag, nil
}

type completedPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

type completeMultipartUpload struct {
	XMLName xml.Name        `xml:"CompleteMultipartUpload"`
	Parts   []completedPart `xml:"Part"`
}

func (s *S3Store) completeMultipart(ctx context.Context, fk, uploadID string, parts []completedPart) error {
	body, err := xml.Marshal(completeMultipartUpload{Parts: parts})
	if err != nil {
		return err
	}
	q := url.Values{"uploadId": {uploadID}}
	req, err := s.newSignedRequest(ctx, http.MethodPost, fk, q, bytes.NewReader(body), int64(len(body)), sha256Hex(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/xml")
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return s3Error("CompleteMultipartUpload", fk, resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	return nil
}

func (s *S3Store) abortMultipart(ctx context.Context, fk, uploadID string) error {
	q := url.Values{"uploadId": {uploadID}}
	req, err := s.newSignedRequest(ctx, http.MethodDelete, fk, q, http.NoBody, 0, sha256Hex(nil))
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (s *S3Store) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	fk, err := s.fullKey(key)
	if err != nil {
		return nil, 0, err
	}
	req, err := s.newSignedRequest(ctx, http.MethodGet, fk, nil, nil, 0, sha256Hex(nil))
	if err != nil {
		return nil, 0, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, 0, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		err := s3Error("GET", fk, resp)
		resp.Body.Close()
		return nil, 0, err
	}
	return resp.Body, resp.ContentLength, nil
}

func (s *S3Store) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	clean, err := CleanKey(key)
	if err != nil {
		return ObjectInfo{}, err
	}
	fk, err := s.fullKey(clean)
	if err != nil {
		return ObjectInfo{}, err
	}
	req, err := s.newSignedRequest(ctx, http.MethodHead, fk, nil, nil, 0, sha256Hex(nil))
	if err != nil {
		return ObjectInfo{}, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return ObjectInfo{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ObjectInfo{}, ErrNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ObjectInfo{}, s3Error("HEAD", fk, resp)
	}
	var modTime time.Time
	if lm := resp.Header.Get("Last-Modified"); lm != "" {
		modTime, _ = http.ParseTime(lm)
	}
	return ObjectInfo{Key: clean, Size: resp.ContentLength, ModTime: modTime}, nil
}

func (s *S3Store) Delete(ctx context.Context, key string) error {
	fk, err := s.fullKey(key)
	if err != nil {
		return err
	}
	req, err := s.newSignedRequest(ctx, http.MethodDelete, fk, nil, nil, 0, sha256Hex(nil))
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return s3Error("DELETE", fk, resp)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (s *S3Store) DeletePrefix(ctx context.Context, prefix string) error {
	clean, err := CleanPrefix(prefix)
	if err != nil {
		return err
	}
	if clean == "" {
		return errors.New("refusing to delete empty storage prefix")
	}
	objs, err := s.List(ctx, clean)
	if err != nil {
		return err
	}
	var errs []error
	for _, o := range objs {
		if err := s.Delete(ctx, o.Key); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

type listBucketV2Result struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	} `xml:"Contents"`
}

func (s *S3Store) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	fp, err := s.fullPrefix(prefix)
	if err != nil {
		return nil, err
	}
	var out []ObjectInfo
	token := ""
	for {
		q := url.Values{"list-type": {"2"}}
		if fp != "" {
			q.Set("prefix", fp)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}
		req, err := s.newSignedRequest(ctx, http.MethodGet, "", q, nil, 0, sha256Hex(nil))
		if err != nil {
			return nil, err
		}
		resp, err := s.client.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			err := s3Error("ListObjectsV2", fp, resp)
			resp.Body.Close()
			return nil, err
		}
		var page listBucketV2Result
		decErr := xml.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&page)
		resp.Body.Close()
		if decErr != nil {
			return nil, fmt.Errorf("s3 list decode: %w", decErr)
		}
		for _, c := range page.Contents {
			mt, _ := time.Parse(time.RFC3339, c.LastModified)
			out = append(out, ObjectInfo{
				Key:     s.stripPrefix(c.Key),
				Size:    c.Size,
				ModTime: mt,
			})
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			break
		}
		token = page.NextContinuationToken
	}
	return out, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func readFullChunk(ctx context.Context, r io.Reader, buf []byte) (int, error) {
	off := 0
	for off < len(buf) {
		if err := ctx.Err(); err != nil {
			return off, err
		}
		n, err := r.Read(buf[off:])
		off += n
		if err != nil {
			return off, err
		}
	}
	return off, nil
}

func s3Error(op, key string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var xmlErr struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	if xml.Unmarshal(body, &xmlErr) == nil && (xmlErr.Code != "" || xmlErr.Message != "") {
		msg := strings.TrimSpace(xmlErr.Code + " " + xmlErr.Message)
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return fmt.Errorf("s3 %s: %s: %s", op, resp.Status, msg)
	}
	return fmt.Errorf("s3 %s: %s", op, resp.Status)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func deriveSigV4Key(secret, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	return hmacSHA256(kService, "aws4_request")
}

// s3Encode encodes a single string per AWS SigV4 URI encoding rules.
func s3Encode(s string, keepSlash bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' || (keepSlash && c == '/') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func s3EncodePath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return s3Encode(p, true)
}

func s3EncodeQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		ek := s3Encode(k, false)
		for _, v := range vals {
			parts = append(parts, ek+"="+s3Encode(v, false))
		}
	}
	return strings.Join(parts, "&")
}
