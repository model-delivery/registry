// Copyright 2026 Spectrum Labs LLC
// SPDX-License-Identifier: Apache-2.0

package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3Config configures the object-store backend. It works with any service
// that speaks the S3 API: AWS S3, MinIO, Cloudflare R2, Backblaze B2, Ceph.
type S3Config struct {
	// Endpoint is the service URL, for example https://s3.us-east-1.amazonaws.com
	// or http://minio:9000. The scheme decides whether TLS is used.
	Endpoint string
	Region   string
	Bucket   string
	// Prefix is prepended to every object key, so a bucket can be shared.
	Prefix string
	// AccessKey and SecretKey are static credentials. When both are empty
	// the credentials come from the environment the process runs in (an
	// instance or pod role).
	AccessKey    string
	SecretKey    string
	SessionToken string
	// StagingDir is local scratch space. An upload is received and verified
	// here before it is sent to the bucket, so it needs room for the
	// largest file being received. It is created if missing and never
	// emptied by the store (see datadir.Dir.ClearStaging).
	StagingDir string
}

// S3 stores blobs as objects named <prefix>sha256/<2 hex>/<digest>.
type S3 struct {
	client *minio.Client
	bucket string
	prefix string
	tmpDir string
}

// NewS3 connects to the bucket and checks that it exists and is reachable.
func NewS3(ctx context.Context, cfg S3Config) (*S3, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("s3: a bucket name is required")
	}
	if cfg.Endpoint == "" {
		cfg.Endpoint = "https://s3.amazonaws.com"
	}
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("s3: endpoint must be a URL such as https://s3.amazonaws.com or http://minio:9000, got %q", cfg.Endpoint)
	}
	creds := credentials.NewIAM("")
	if cfg.AccessKey != "" || cfg.SecretKey != "" {
		creds = credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, cfg.SessionToken)
	}
	client, err := minio.New(u.Host, &minio.Options{Creds: creds, Secure: u.Scheme == "https", Region: cfg.Region})
	if err != nil {
		return nil, fmt.Errorf("s3: %w", err)
	}
	if err := os.MkdirAll(cfg.StagingDir, 0o750); err != nil {
		return nil, fmt.Errorf("s3: create staging dir: %w", err)
	}
	prefix := strings.Trim(cfg.Prefix, "/")
	if prefix != "" {
		prefix += "/"
	}
	s := &S3{client: client, bucket: cfg.Bucket, prefix: prefix, tmpDir: cfg.StagingDir}

	ok, err := client.BucketExists(ctx, cfg.Bucket)
	if err != nil {
		return nil, fmt.Errorf("s3: cannot reach bucket %q at %s: %w", cfg.Bucket, cfg.Endpoint, err)
	}
	if !ok {
		return nil, fmt.Errorf("s3: bucket %q does not exist at %s; create it first", cfg.Bucket, cfg.Endpoint)
	}
	return s, nil
}

func (s *S3) key(digest string) (string, error) {
	k, err := blobKey(digest)
	if err != nil {
		return "", err
	}
	return s.prefix + k, nil
}

func isNoSuchKey(err error) bool {
	code := minio.ToErrorResponse(err).Code
	return code == "NoSuchKey" || code == "NotFound"
}

// Stage receives and verifies the bytes on local disk. Nothing is sent to
// the bucket until Publish, so an upload that fails verification never
// becomes an object.
func (s *S3) Stage(ctx context.Context, r io.Reader, want Expect) (Staged, error) {
	return stage(ctx, s.tmpDir, r, want, s.publish)
}

// publish uploads a staged file to the bucket under its digest.
//
// It uploads even when an object is already there. Nothing the bucket can
// say about that object vouches for its content against someone who can
// write to the bucket: its size and metadata are theirs to set, its ETag is
// not a digest of the content on every service or for every kind of
// upload, and a checksum the service computed is not offered by every
// S3-compatible service. Reading the object back to compare would cost as
// much as the upload. The bytes are on local disk already, verified, and
// a publish over an existing object is rare (the registry skips an upload
// whose blob it has recorded), so the verified copy is sent: storing a
// file again then also repairs a copy that was damaged in the bucket.
func (s *S3) publish(ctx context.Context, tmp string, info Info) error {
	key, err := s.key(info.SHA256)
	if err != nil {
		return err
	}
	f, err := os.Open(tmp) //nolint:gosec // a staging file this store just wrote.
	if err != nil {
		return fmt.Errorf("s3: reopen staged %s: %w", info.SHA256, err)
	}
	// Closed before returning, so the caller can remove the staging file.
	defer func() { _ = f.Close() }()
	// The size is known, so large files go up as a multipart upload, which
	// the object store only turns into an object once every part arrived.
	if _, err := s.client.PutObject(ctx, s.bucket, key, f, info.Size,
		minio.PutObjectOptions{ContentType: "application/octet-stream"}); err != nil {
		return fmt.Errorf("s3: upload %s: %w", info.SHA256, err)
	}
	return nil
}

// Open returns the object. Reads and seeks become ranged requests, so a
// client asking for part of a file only pulls that part from the bucket.
func (s *S3) Open(ctx context.Context, digest string) (io.ReadSeekCloser, int64, error) {
	key, err := s.key(digest)
	if err != nil {
		return nil, 0, err
	}
	obj, err := s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, 0, fmt.Errorf("s3: open %s: %w", digest, err)
	}
	st, err := obj.Stat()
	if err != nil {
		_ = obj.Close()
		if isNoSuchKey(err) {
			return nil, 0, fmt.Errorf("%w: %s", ErrNotFound, digest)
		}
		return nil, 0, fmt.Errorf("s3: stat %s: %w", digest, err)
	}
	return obj, st.Size, nil
}

// Delete removes the object. Deleting an absent object is not an error.
func (s *S3) Delete(ctx context.Context, digest string) error {
	key, err := s.key(digest)
	if err != nil {
		return err
	}
	if err := s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{}); err != nil && !isNoSuchKey(err) {
		return fmt.Errorf("s3: delete %s: %w", digest, err)
	}
	return nil
}

// PresignGet returns a URL that downloads the object without credentials
// until ttl passes.
func (s *S3) PresignGet(ctx context.Context, digest string, ttl time.Duration) (string, error) {
	key, err := s.key(digest)
	if err != nil {
		return "", err
	}
	u, err := s.client.PresignedGetObject(ctx, s.bucket, key, ttl, nil)
	if err != nil {
		return "", fmt.Errorf("s3: presign %s: %w", digest, err)
	}
	return u.String(), nil
}
