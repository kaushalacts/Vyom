package azureblob

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/streaming"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/storage"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Writing needs more than a scan: the credential must allow creating blobs
// (SAS permissions "c" and "w", or the "Storage Blob Data Contributor" role).
// Read-only credentials keep working for scans; only writes fail.

var (
	_ storage.Writer  = (*Provider)(nil)
	_ storage.Deleter = (*Provider)(nil)
)

// maxPutBytes bounds a single upload. Optimized images are far below this;
// the limit exists so a bug cannot stream something unbounded to storage.
const maxPutBytes = 256 << 20

// Azure metadata names must be C# identifiers.
var metadataKey = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// Put implements storage.Writer. Without opts.Overwrite the upload carries
// If-None-Match: *, so Azure itself refuses to replace an existing blob, even
// one created between Vyom's check and its write.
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

	meta := map[string]*string{}
	for k, v := range opts.Metadata {
		k = strings.ToLower(k)
		if !metadataKey.MatchString(k) {
			return nil, providererr.Configuration(ProviderName, "Put", fmt.Sprintf("invalid metadata name %q", k))
		}
		meta[k] = &v
	}
	uo := &blockblob.UploadOptions{
		Metadata:    meta,
		HTTPHeaders: &blob.HTTPHeaders{},
	}
	if opts.ContentType != "" {
		uo.HTTPHeaders.BlobContentType = &opts.ContentType
	}
	if opts.CacheControl != "" {
		uo.HTTPHeaders.BlobCacheControl = &opts.CacheControl
	}
	if !opts.Overwrite {
		noneMatch := azcore.ETagAny
		uo.AccessConditions = &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfNoneMatch: &noneMatch}}
	}

	resp, err := p.client.NewBlockBlobClient(key).Upload(ctx, streaming.NopCloser(bytes.NewReader(buf)), uo)
	if err != nil {
		return nil, p.classify(err, "Put", key)
	}
	m := p.baseMetadata(key)
	m.SizeBytes = size
	m.ContentType = opts.ContentType
	m.LastModified = derefTime(resp.LastModified)
	m.BlobType = "BlockBlob"
	if resp.ETag != nil {
		m.ETag = strings.Trim(string(*resp.ETag), `"`)
	}
	return &m, nil
}

// DeleteIfMatch implements storage.Deleter.
func (p *Provider) DeleteIfMatch(ctx context.Context, key, etag string) error {
	if err := validateKey(key); err != nil {
		return err
	}
	if strings.TrimSpace(etag) == "" {
		return providererr.Configuration(ProviderName, "DeleteIfMatch", "refusing an unconditional delete: etag is empty")
	}
	match := azcore.ETag(`"` + strings.Trim(etag, `"`) + `"`)
	_, err := p.client.NewBlobClient(key).Delete(ctx, &blob.DeleteOptions{
		AccessConditions: &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfMatch: &match}},
	})
	if err != nil {
		return p.classify(err, "DeleteIfMatch", key)
	}
	return nil
}
