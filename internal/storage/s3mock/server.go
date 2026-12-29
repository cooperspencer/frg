// Package s3mock provides an in-process S3-compatible HTTP test server
// supporting single-part PUT, multipart upload (create/upload/complete/abort),
// GET, HEAD, DELETE, ListObjectsV2, and SigV4 Authorization header verification.
package s3mock

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type object struct {
	data    []byte
	modTime time.Time
	etag    string
}

type multipart struct {
	key   string
	parts map[int][]byte
}

// Server is an in-memory S3-compatible test server (path-style).
type Server struct {
	*httptest.Server
	Bucket    string
	AccessKey string

	mu            sync.Mutex
	objects       map[string]object
	uploads       map[string]*multipart
	nextUploadID  int
	AbortedCount  int
	MultipartDone int
}

// New creates and starts a mock S3 server accepting requests for bucket.
func New(bucket, accessKey string) *Server {
	s := &Server{
		Bucket:    bucket,
		AccessKey: accessKey,
		objects:   map[string]object{},
		uploads:   map[string]*multipart{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	return s
}

// ObjectCount returns the number of committed objects.
func (s *Server) ObjectCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.objects)
}

// ActiveUploads returns the number of uncommitted multipart uploads.
func (s *Server) ActiveUploads() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.uploads)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if s.AccessKey != "" {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential="+s.AccessKey+"/") {
			http.Error(w, "AccessDenied", http.StatusForbidden)
			return
		}
	}
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	bucket, key, _ := strings.Cut(trimmed, "/")
	if bucket != s.Bucket {
		http.Error(w, "NoSuchBucket", http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	switch r.Method {
	case http.MethodGet:
		if key == "" && q.Get("list-type") == "2" {
			s.handleList(w, q.Get("prefix"))
			return
		}
		s.handleGet(w, key, false)
	case http.MethodHead:
		s.handleGet(w, key, true)
	case http.MethodPut:
		if uid := q.Get("uploadId"); uid != "" {
			s.handleUploadPart(w, r, uid, q.Get("partNumber"))
			return
		}
		s.handlePut(w, r, key)
	case http.MethodPost:
		if _, ok := q["uploads"]; ok {
			s.handleCreateMultipart(w, key)
			return
		}
		if uid := q.Get("uploadId"); uid != "" {
			s.handleCompleteMultipart(w, r, uid)
			return
		}
		http.Error(w, "BadRequest", http.StatusBadRequest)
	case http.MethodDelete:
		if uid := q.Get("uploadId"); uid != "" {
			s.handleAbortMultipart(w, uid)
			return
		}
		s.handleDelete(w, key)
	default:
		http.Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleGet(w http.ResponseWriter, key string, headOnly bool) {
	s.mu.Lock()
	obj, ok := s.objects[key]
	s.mu.Unlock()
	if !ok {
		http.Error(w, "NoSuchKey", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
	w.Header().Set("ETag", obj.etag)
	w.Header().Set("Last-Modified", obj.modTime.UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
	if !headOnly {
		_, _ = w.Write(obj.data)
	}
}

func (s *Server) handlePut(w http.ResponseWriter, r *http.Request, key string) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sum := md5.Sum(b)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	s.mu.Lock()
	s.objects[key] = object{data: b, modTime: time.Now().UTC(), etag: etag}
	s.mu.Unlock()
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleDelete(w http.ResponseWriter, key string) {
	s.mu.Lock()
	delete(s.objects, key)
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleList(w http.ResponseWriter, prefix string) {
	s.mu.Lock()
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	type item struct {
		Key          string `xml:"Key"`
		Size         int64  `xml:"Size"`
		LastModified string `xml:"LastModified"`
	}
	type resp struct {
		XMLName     xml.Name `xml:"ListBucketResult"`
		IsTruncated bool     `xml:"IsTruncated"`
		Contents    []item   `xml:"Contents"`
	}
	out := resp{}
	for _, k := range keys {
		o := s.objects[k]
		out.Contents = append(out.Contents, item{Key: k, Size: int64(len(o.data)), LastModified: o.modTime.Format(time.RFC3339)})
	}
	s.mu.Unlock()
	b, _ := xml.Marshal(out)
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

func (s *Server) handleCreateMultipart(w http.ResponseWriter, key string) {
	s.mu.Lock()
	s.nextUploadID++
	uid := fmt.Sprintf("up-%d", s.nextUploadID)
	s.uploads[uid] = &multipart{key: key, parts: map[int][]byte{}}
	s.mu.Unlock()
	type resp struct {
		XMLName  xml.Name `xml:"InitiateMultipartUploadResult"`
		UploadID string   `xml:"UploadId"`
	}
	b, _ := xml.Marshal(resp{UploadID: uid})
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

func (s *Server) handleUploadPart(w http.ResponseWriter, r *http.Request, uid, partStr string) {
	pn, err := strconv.Atoi(partStr)
	if err != nil || pn < 1 {
		http.Error(w, "InvalidPart", http.StatusBadRequest)
		return
	}
	b, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	sum := md5.Sum(b)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	s.mu.Lock()
	mp, ok := s.uploads[uid]
	if ok {
		mp.parts[pn] = b
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, "NoSuchUpload", http.StatusNotFound)
		return
	}
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleCompleteMultipart(w http.ResponseWriter, r *http.Request, uid string) {
	type part struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
	}
	type req struct {
		Parts []part `xml:"Part"`
	}
	var body req
	if err := xml.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	mp, ok := s.uploads[uid]
	if !ok {
		s.mu.Unlock()
		http.Error(w, "NoSuchUpload", http.StatusNotFound)
		return
	}
	var combined []byte
	for _, p := range body.Parts {
		chunk, exists := mp.parts[p.PartNumber]
		if !exists {
			s.mu.Unlock()
			http.Error(w, "InvalidPart", http.StatusBadRequest)
			return
		}
		combined = append(combined, chunk...)
	}
	sum := md5.Sum(combined)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	s.objects[mp.key] = object{data: combined, modTime: time.Now().UTC(), etag: etag}
	delete(s.uploads, uid)
	s.MultipartDone++
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<CompleteMultipartUploadResult/>`))
}

func (s *Server) handleAbortMultipart(w http.ResponseWriter, uid string) {
	s.mu.Lock()
	if _, ok := s.uploads[uid]; ok {
		delete(s.uploads, uid)
		s.AbortedCount++
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}
