package s3store

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Writing needs more than a scan: s3:PutObject to write copies and
// s3:DeleteObject to roll them back. Read-only credentials keep working for
// scans; only writes fail.

var (
	_ storage.Writer  = (*Provider)(nil)
	_ storage.Deleter = (*Provider)(nil)
)

// maxPutBytes bounds a single upload. Optimized images are far below this;
// the limit exists so a bug cannot stream something unbounded to storage.
// It is also below S3's 5 GiB single-PUT limit.
const maxPutBytes = 256 << 20

// Metadata names: the same rule as the Azure connector, so a manifest written
// for one provider is valid for the other.
var metadataKey = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// Put implements storage.Writer.
//
// Without opts.Overwrite the object must not exist, checked twice: a HEAD
// first, because some S3-compatible services ignore conditional headers on
// PUT, and then If-None-Match: * on the PUT itself, so that AWS (and services
// that support it) refuse an object created between the two requests.
func (p *Provider) Put(ctx context.Context, key string, data io.Reader, size int64, opts storage.PutOptions) (*models.ObjectMetadata, error) {
	if err := validateKey(key); err != nil {
		return nil, err
	}
	if size < 0 || size > maxPutBytes {
		return nil, providererr.Configuration(ProviderName, "Put", fmt.Sprintf("size %d outside 0..%d", size, maxPutBytes))
	}
	buf, err := io.ReadAll(io.LimitReader(data, size+1))
	if err != nil {
		return nil, providererr.Wrap(err, ProviderName, "Put:read", providererr.KindInternal)
	}
	if int64(len(buf)) != size {
		return nil, providererr.Configuration(ProviderName, "Put", fmt.Sprintf("got %d bytes, declared %d", len(buf), size))
	}

	meta := map[string]string{}
	for k, v := range opts.Metadata {
		k = strings.ToLower(k)
		if !metadataKey.MatchString(k) {
			return nil, providererr.Configuration(ProviderName, "Put", fmt.Sprintf("invalid metadata name %q", k))
		}
		meta[k] = v
	}

	in := &s3.PutObjectInput{
		Bucket:        aws.String(p.settings.Bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(buf),
		ContentLength: aws.Int64(size),
		Metadata:      meta,
	}
	if opts.ContentType != "" {
		in.ContentType = aws.String(opts.ContentType)
	}
	if opts.CacheControl != "" {
		in.CacheControl = aws.String(opts.CacheControl)
	}
	if !opts.Overwrite {
		if err := p.ensureAbsent(ctx, key); err != nil {
			return nil, err
		}
		in.IfNoneMatch = aws.String("*")
	}

	resp, err := p.client.PutObject(ctx, in)
	if err != nil {
		return nil, p.classify(err, "Put", key)
	}
	m := p.baseMetadata(key)
	m.SizeBytes = size
	m.ContentType = opts.ContentType
	m.ETag = trimETag(resp.ETag)
	return &m, nil
}

// ensureAbsent fails with KindConflict if key exists.
func (p *Provider) ensureAbsent(ctx context.Context, key string) error {
	_, err := p.GetMetadata(ctx, key)
	switch {
	case err == nil:
		return providererr.New(providererr.KindConflict, ProviderName, "Put", nil,
			providererr.WithStatus(412),
			providererr.WithMessage(fmt.Sprintf("object %q already exists; Vyom never overwrites", key)))
	case providererr.Is(err, providererr.KindNotFound):
		return nil
	default:
		return err
	}
}

// DeleteIfMatch implements storage.Deleter.
//
// The ETag is compared on a HEAD first, then the DELETE carries If-Match so
// that AWS rejects a copy changed between the two requests. A service that
// does not implement conditional deletes (501) gets a plain DELETE after the
// HEAD check passed, and the narrower guarantee is logged.
func (p *Provider) DeleteIfMatch(ctx context.Context, key, etag string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	etag = strings.Trim(strings.TrimSpace(etag), `"`)
	if etag == "" {
		return providererr.Configuration(ProviderName, "DeleteIfMatch", "refusing an unconditional delete: etag is empty")
	}

	cur, err := p.GetMetadata(ctx, key)
	if err != nil {
		return err
	}
	if cur.ETag != etag {
		return providererr.New(providererr.KindConflict, ProviderName, "DeleteIfMatch", nil,
			providererr.WithStatus(412),
			providererr.WithMessage(fmt.Sprintf("object %q changed since Vyom wrote it, so it was left in place", key)))
	}

	in := &s3.DeleteObjectInput{
		Bucket:  aws.String(p.settings.Bucket),
		Key:     aws.String(key),
		IfMatch: aws.String(`"` + etag + `"`),
	}
	_, err = p.client.DeleteObject(ctx, in)
	if err != nil && isNotImplemented(err) {
		p.log.Warn("storage does not support conditional deletes; deleting after an ETag check",
			"bucket", p.settings.Bucket, "key", key)
		in.IfMatch = nil
		_, err = p.client.DeleteObject(ctx, in)
	}
	if err != nil {
		return p.classify(err, "DeleteIfMatch", key)
	}
	return nil
}
