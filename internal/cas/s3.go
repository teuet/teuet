package cas

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/teuet/teuet/internal/domain"
)

const (
	s3Service          = "s3"
	s3UnsignedPayload  = "UNSIGNED-PAYLOAD"
	s3MaxPresignExpiry = 7 * 24 * time.Hour
)

type s3Store struct {
	endpoint     *url.URL
	bucket       string
	prefix       string
	region       string
	accessKey    string
	secretKey    string
	usePathStyle bool
	client       *http.Client
	clock        domain.Clock
}

// NewS3 constructs a pure-Go S3-compatible CAS store using AWS Signature Version 4 (SPEC §11.1, §11.3).
func NewS3(cfg S3Config) (Store, error) {
	rawEndpoint := strings.TrimSpace(cfg.Endpoint)
	if rawEndpoint == "" {
		return nil, errors.New("s3 cas requires non-empty endpoint")
	}
	endpoint, err := url.Parse(rawEndpoint)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Host == "" {
		return nil, fmt.Errorf("invalid s3 cas endpoint %q", cfg.Endpoint)
	}
	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" || strings.Contains(bucket, "/") {
		return nil, fmt.Errorf("invalid s3 cas bucket %q", cfg.Bucket)
	}
	if cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
		return nil, errors.New("s3 cas requires access key ID and secret access key")
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	return &s3Store{
		endpoint:     endpoint,
		bucket:       bucket,
		prefix:       strings.Trim(strings.TrimSpace(cfg.Prefix), "/"),
		region:       region,
		accessKey:    cfg.AccessKeyID,
		secretKey:    cfg.SecretAccessKey,
		usePathStyle: cfg.UsePathStyle,
		client:       client,
		clock:        cfg.Clock,
	}, nil
}

func (s *s3Store) Put(ctx context.Context, artifactType domain.ArtifactType, schemaVer int, retentionClass string, body []byte) (domain.Artifact, error) {
	return putObject(ctx, s, artifactType, schemaVer, retentionClass, body)
}

func (s *s3Store) PutRaw(ctx context.Context, expected domain.Hash, content []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := checkRawContent(expected, content); err != nil {
		return err
	}
	resp, err := s.doRequest(ctx, http.MethodPut, s.objectKey(expected), content)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent:
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	default:
		return s3StatusError(http.MethodPut, resp)
	}
}

func (s *s3Store) Get(ctx context.Context, digest domain.Hash) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !domain.ValidDigest(digest) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidRef, digest)
	}
	resp, err := s.doRequest(ctx, http.MethodGet, s.objectKey(digest), nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, s3StatusError(http.MethodGet, resp)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if domain.SHA256Hex(data) != digest {
		return nil, ErrDigestMismatch
	}
	return data, nil
}

func (s *s3Store) Stat(ctx context.Context, digest domain.Hash) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if !domain.ValidDigest(digest) {
		return 0, fmt.Errorf("%w: %q", ErrInvalidRef, digest)
	}
	resp, err := s.doRequest(ctx, http.MethodHead, s.objectKey(digest), nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode == http.StatusNotFound {
		return 0, ErrNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return 0, s3StatusError(http.MethodHead, resp)
	}
	if resp.ContentLength >= 0 {
		return resp.ContentLength, nil
	}
	if rawLen := resp.Header.Get("Content-Length"); rawLen != "" {
		size, err := strconv.ParseInt(rawLen, 10, 64)
		if err == nil && size >= 0 {
			return size, nil
		}
	}
	return 0, errors.New("s3 head response missing content-length")
}

func (s *s3Store) Verify(ctx context.Context, artifact domain.Artifact) error {
	return verifyObject(ctx, s, artifact)
}

func (s *s3Store) Delete(ctx context.Context, digest domain.Hash) error {
	if !domain.ValidDigest(digest) {
		return ErrInvalidRef
	}
	resp, err := s.doRequest(ctx, http.MethodDelete, s.objectKey(digest), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK, http.StatusNotFound:
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	default:
		return s3StatusError(http.MethodDelete, resp)
	}
}

func (s *s3Store) PresignUpload(ctx context.Context, digest domain.Hash, size int64, ttl time.Duration) (PresignedURL, error) {
	if size < 0 {
		return PresignedURL{}, fmt.Errorf("%w: negative upload size %d", ErrInvalidRef, size)
	}
	return s.presign(ctx, http.MethodPut, digest, ttl)
}

func (s *s3Store) PresignDownload(ctx context.Context, digest domain.Hash, ttl time.Duration) (PresignedURL, error) {
	return s.presign(ctx, http.MethodGet, digest, ttl)
}

func (s *s3Store) presign(ctx context.Context, method string, digest domain.Hash, ttl time.Duration) (PresignedURL, error) {
	if err := ctx.Err(); err != nil {
		return PresignedURL{}, err
	}
	if !domain.ValidDigest(digest) {
		return PresignedURL{}, fmt.Errorf("%w: %q", ErrInvalidRef, digest)
	}
	if ttl <= 0 {
		ttl = DefaultPresignTTL
	}
	if ttl > s3MaxPresignExpiry {
		return PresignedURL{}, fmt.Errorf("s3 presign ttl %s exceeds maximum %s", ttl, s3MaxPresignExpiry)
	}
	expiresSec := int64(ttl / time.Second)
	if ttl%time.Second != 0 || expiresSec == 0 {
		expiresSec++
	}
	now := nowUTC(s.clock)
	rawURL, host, canonicalURI := s.objectURL(s.objectKey(digest))
	signedURL := sigV4PresignURL(method, rawURL, host, canonicalURI, s.accessKey, s.secretKey, s.region, s3Service, now, expiresSec)
	return PresignedURL{
		Method:    method,
		URL:       signedURL,
		ExpiresAt: now.Add(time.Duration(expiresSec) * time.Second).UTC(),
	}, nil
}

func (s *s3Store) objectKey(digest domain.Hash) string {
	if s.prefix != "" {
		return s.prefix + "/" + string(digest)
	}
	return string(digest)
}

func (s *s3Store) objectURL(key string) (rawURL, host, canonicalURI string) {
	basePath := strings.TrimRight(s.endpoint.Path, "/")
	var rawHost, rawPath string
	if s.usePathStyle {
		rawHost = s.endpoint.Host
		rawPath = basePath + "/" + s.bucket + "/" + key
	} else {
		rawHost = s.bucket + "." + s.endpoint.Host
		rawPath = basePath + "/" + key
	}
	canonicalURI = awsURIEncode(rawPath, false)
	host = canonicalHost(s.endpoint.Scheme, rawHost)
	rawURL = s.endpoint.Scheme + "://" + host + canonicalURI
	return rawURL, host, canonicalURI
}

func (s *s3Store) doRequest(ctx context.Context, method, key string, body []byte) (*http.Response, error) {
	rawURL, host, canonicalURI := s.objectURL(key)
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Host = host
	if method == http.MethodPut {
		req.ContentLength = int64(len(body))
		req.Header.Set("Content-Type", "application/octet-stream")
	}

	now := nowUTC(s.clock)
	amzDate := now.Format("20060102T150405Z")
	payloadHash := string(domain.SHA256Hex(body))
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	signHeaders := http.Header{
		"Host":                 {host},
		"X-Amz-Date":           {amzDate},
		"X-Amz-Content-Sha256": {payloadHash},
	}
	authHeader, _ := sigV4Sign(method, canonicalURI, "", signHeaders, payloadHash, s.accessKey, s.secretKey, s.region, s3Service, now)
	req.Header.Set("Authorization", authHeader)
	return s.client.Do(req)
}

func s3StatusError(method string, resp *http.Response) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	_, _ = io.Copy(io.Discard, resp.Body)
	msg := strings.TrimSpace(string(snippet))
	if msg == "" {
		return fmt.Errorf("s3 %s failed with status %d", method, resp.StatusCode)
	}
	return fmt.Errorf("s3 %s failed with status %d: %s", method, resp.StatusCode, msg)
}

func sigV4PresignURL(method, rawURL, host, canonicalURI, accessKey, secretKey, region, service string, now time.Time, expiresSec int64) string {
	utc := now.UTC()
	amzDate := utc.Format("20060102T150405Z")
	dateStamp := utc.Format("20060102")
	scope := dateStamp + "/" + region + "/" + service + "/aws4_request"

	q := url.Values{
		"X-Amz-Algorithm":     {"AWS4-HMAC-SHA256"},
		"X-Amz-Credential":    {accessKey + "/" + scope},
		"X-Amz-Date":          {amzDate},
		"X-Amz-Expires":       {strconv.FormatInt(expiresSec, 10)},
		"X-Amz-SignedHeaders": {"host"},
	}
	canonicalQuery := canonicalQueryString(q)
	_, sig := sigV4Sign(method, canonicalURI, canonicalQuery, http.Header{"Host": {host}}, s3UnsignedPayload, accessKey, secretKey, region, service, utc)
	return rawURL + "?" + canonicalQuery + "&X-Amz-Signature=" + sig
}

func sigV4Sign(method, canonicalURI, canonicalQuery string, headers http.Header, payloadHash, accessKey, secretKey, region, service string, now time.Time) (authHeader, signature string) {
	utc := now.UTC()
	amzDate := utc.Format("20060102T150405Z")
	dateStamp := utc.Format("20060102")
	scope := dateStamp + "/" + region + "/" + service + "/aws4_request"

	canonicalHeaders, signedHeaders := canonicalizeHeaders(headers)
	canonicalRequest := strings.Join([]string{
		method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		string(domain.SHA256Hex([]byte(canonicalRequest))),
	}, "\n")

	key := deriveSigV4Key(secretKey, dateStamp, region, service)
	signature = hex.EncodeToString(hmacSHA256(key, []byte(stringToSign)))
	authHeader = fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", accessKey, scope, signedHeaders, signature)
	return authHeader, signature
}

func deriveSigV4Key(secretKey, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(region))
	kService := hmacSHA256(kRegion, []byte(service))
	return hmacSHA256(kService, []byte("aws4_request"))
}

func canonicalizeHeaders(headers http.Header) (canonical, signed string) {
	normalized := make(map[string][]string, len(headers))
	names := make([]string, 0, len(headers))
	for name, vals := range headers {
		lower := strings.ToLower(strings.TrimSpace(name))
		if _, seen := normalized[lower]; !seen {
			names = append(names, lower)
		}
		for _, v := range vals {
			normalized[lower] = append(normalized[lower], strings.Join(strings.Fields(v), " "))
		}
	}
	slices.Sort(names)

	var b strings.Builder
	for _, name := range names {
		b.WriteString(name)
		b.WriteByte(':')
		b.WriteString(strings.Join(normalized[name], ","))
		b.WriteByte('\n')
	}
	return b.String(), strings.Join(names, ";")
}

func canonicalQueryString(values url.Values) string {
	type pair struct{ k, v string }
	pairs := make([]pair, 0, len(values))
	for k, vals := range values {
		ek := awsURIEncode(k, true)
		if len(vals) == 0 {
			pairs = append(pairs, pair{ek, ""})
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, pair{ek, awsURIEncode(v, true)})
		}
	}
	slices.SortFunc(pairs, func(a, b pair) int {
		if a.k != b.k {
			return strings.Compare(a.k, b.k)
		}
		return strings.Compare(a.v, b.v)
	})
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(p.k)
		b.WriteByte('=')
		b.WriteString(p.v)
	}
	return b.String()
}

func awsURIEncode(s string, encodeSlash bool) string {
	const hexUpper = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		c := s[i]
		if isAWSUnreserved(c) || (!encodeSlash && c == '/') {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexUpper[c>>4])
		b.WriteByte(hexUpper[c&0x0f])
	}
	return b.String()
}

func isAWSUnreserved(c byte) bool {
	return ('A' <= c && c <= 'Z') ||
		('a' <= c && c <= 'z') ||
		('0' <= c && c <= '9') ||
		c == '-' || c == '_' || c == '.' || c == '~'
}

func canonicalHost(scheme, host string) string {
	h, p, err := net.SplitHostPort(host)
	if err != nil {
		return host
	}
	if (scheme == "http" && p == "80") || (scheme == "https" && p == "443") {
		return h
	}
	return host
}
