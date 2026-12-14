package logbucket

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/kaushalacts/vyom/internal/cdn"
	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/internal/transport"
)

// ErrMalformedLog marks a file that is not a log of the expected format.
// Connectors wrap it from their parsers; ReadAll then skips the file instead
// of failing the whole fetch.
var ErrMalformedLog = errors.New("malformed log file")

// Client reads log files from one bucket.
type Client struct {
	provider string
	settings Settings
	api      *s3.Client
	redactor *providererr.Redactor
	log      transport.Logger
}

// New builds a client for s. It performs no network I/O; with default auth
// it reads the shared AWS config files. provider names the connector in
// errors and logs.
func New(ctx context.Context, provider string, s Settings, opts cdn.FactoryOptions) (*Client, error) {
	if opts.Resolver == nil {
		return nil, providererr.Internal(provider, "New", fmt.Errorf("nil SecretResolver"))
	}
	c := &Client{provider: provider, settings: s, log: opts.Log}
	if c.log == nil {
		c.log = transport.NopLogger()
	}

	var cfg aws.Config
	switch s.Auth {
	case AuthStatic:
		id, err := c.secret(opts.Resolver, "access_key_id_env", s.AccessKeyIDEnv)
		if err != nil {
			return nil, err
		}
		key, err := c.secret(opts.Resolver, "secret_access_key_env", s.SecretAccessKeyEnv)
		if err != nil {
			return nil, err
		}
		var token string
		if s.SessionTokenEnv != "" {
			if token, err = c.secret(opts.Resolver, "session_token_env", s.SessionTokenEnv); err != nil {
				return nil, err
			}
		}
		c.redactor = providererr.NewRedactor(key, token)
		// Built by hand so AWS_* variables and ~/.aws files on the host do
		// not leak into a provider configured with static keys.
		cfg = aws.Config{
			Region:      s.Region,
			Credentials: aws.NewCredentialsCache(credentials.NewStaticCredentialsProvider(id, key, token)),
		}
	case AuthDefault:
		var loadOpts []func(*config.LoadOptions) error
		if s.Region != "" {
			loadOpts = append(loadOpts, config.WithRegion(s.Region))
		}
		if s.Profile != "" {
			loadOpts = append(loadOpts, config.WithSharedConfigProfile(s.Profile))
		}
		var err error
		cfg, err = config.LoadDefaultConfig(ctx, loadOpts...)
		if err != nil {
			return nil, providererr.Configuration(provider, "New",
				"could not load the AWS configuration: "+providererr.Redact(err.Error()))
		}
		c.redactor = providererr.NewRedactor()
		if cfg.Region == "" {
			return nil, providererr.Configuration(provider, "New",
				fmt.Sprintf("no region: set option %q to the log bucket's region, or AWS_REGION, or a region in the AWS profile", OptRegion))
		}
		c.settings.Region = cfg.Region
	default:
		return nil, providererr.Internal(provider, "New", fmt.Errorf("unhandled auth mode %q", s.Auth))
	}

	cfg.AppID = applicationID(opts.UserAgent)
	if opts.HTTPClient != nil {
		cfg.HTTPClient = opts.HTTPClient
	}
	c.api = s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = s.PathStyle
		if s.Endpoint != nil {
			o.BaseEndpoint = aws.String(s.Endpoint.String())
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		}
	})
	return c, nil
}

func (c *Client) secret(r cdn.SecretResolver, ref, envName string) (string, error) {
	v, ok := r.Lookup(envName)
	if !ok || strings.TrimSpace(v) == "" {
		return "", providererr.Configuration(c.provider, "New",
			fmt.Sprintf("environment variable %s (credential %s) is not set", envName, ref))
	}
	return strings.TrimSpace(v), nil
}

// applicationID derives the SDK's app ID, which goes into the User-Agent.
func applicationID(userAgent string) string {
	id := strings.Fields(userAgent + " vyom")[0]
	if len(id) > 50 {
		id = id[:50]
	}
	return id
}

// Settings returns the client's settings, with the region resolved.
func (c *Client) Settings() Settings { return c.settings }

// Any reports whether at least one object exists under prefix. It needs the
// same s3:ListBucket permission a fetch does.
func (c *Client) Any(ctx context.Context, prefix string) (bool, error) {
	out, err := c.api.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(c.settings.Bucket), Prefix: aws.String(prefix), MaxKeys: aws.Int32(1),
	})
	if err != nil {
		return false, c.classify(err, "Ping", "")
	}
	return len(out.Contents) > 0, nil
}

// List calls fn for every key under prefix, page by page.
func (c *Client) List(ctx context.Context, prefix string, fn func(key string)) error {
	pager := s3.NewListObjectsV2Paginator(c.api, &s3.ListObjectsV2Input{
		Bucket: aws.String(c.settings.Bucket), Prefix: aws.String(prefix),
	})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return c.classify(err, "ListLogs", "")
		}
		for _, o := range page.Contents {
			fn(aws.ToString(o.Key))
		}
	}
	return nil
}

// Open returns the content of key, decompressed when it is gzipped. A file
// that starts like gzip but is not is an ErrMalformedLog.
func (c *Client) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	out, err := c.api.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(c.settings.Bucket), Key: aws.String(key)})
	if err != nil {
		return nil, c.classify(err, "GetLog", key)
	}
	body := bufio.NewReader(out.Body)
	if magic, _ := body.Peek(2); len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(body)
		if err != nil {
			_ = out.Body.Close()
			return nil, fmt.Errorf("%w: %v", ErrMalformedLog, err)
		}
		return readCloser{Reader: gz, close: func() error { _ = gz.Close(); return out.Body.Close() }}, nil
	}
	return readCloser{Reader: body, close: out.Body.Close}, nil
}

type readCloser struct {
	io.Reader
	close func() error
}

func (r readCloser) Close() error { return r.close() }

// ReadAll opens every key, at most concurrency at a time, and calls read
// with its content. read runs concurrently and must do its own locking.
//
// A file read returns ErrMalformedLog for is skipped and its key returned in
// bad; a file deleted since it was listed is skipped with a warning. Any
// other error stops the remaining reads and is returned.
func (c *Client) ReadAll(ctx context.Context, keys []string, concurrency int, read func(key string, r io.Reader) error) (bad []string, err error) {
	var (
		mu       sync.Mutex
		firstErr error
	)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	jobs := make(chan string)
	var wg sync.WaitGroup
	for range min(max(concurrency, 1), max(len(keys), 1)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for key := range jobs {
				err := c.readOne(ctx, key, read)
				mu.Lock()
				switch {
				case err == nil:
				case errors.Is(err, ErrMalformedLog):
					bad = append(bad, key)
					c.log.Warn("skipping unreadable log file", "provider", c.provider, "key", key, "error", err.Error())
				case providererr.Is(err, providererr.KindNotFound):
					// Deleted (by a lifecycle rule) since it was listed.
					c.log.Warn("log file disappeared before it was read", "provider", c.provider, "key", key)
				default:
					if firstErr == nil {
						firstErr = err
						cancel()
					}
				}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, key := range keys {
		select {
		case jobs <- key:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, providererr.Wrap(err, c.provider, "ReadLogs", providererr.KindCancelled)
	}
	return bad, nil
}

func (c *Client) readOne(ctx context.Context, key string, read func(string, io.Reader) error) error {
	r, err := c.Open(ctx, key)
	if err != nil {
		return err
	}
	defer r.Close()
	if err := read(key, r); err != nil {
		if ctx.Err() != nil {
			return providererr.Wrap(ctx.Err(), c.provider, "GetLog", providererr.KindCancelled)
		}
		return err
	}
	return nil
}
