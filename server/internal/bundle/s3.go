package bundle

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/sudoalex-zombie/corso/server/internal/product"
)

// Bundles and the active-host marker live under this key prefix at the
// bucket root, outside the engine's repo prefix.
const s3Dir = product.Slug + "-config/"

type S3Target struct {
	Endpoint   string
	Bucket     string
	Region     string
	AccessKey  string
	SecretKey  string
	DisableTLS bool
	SkipVerify bool
}

func (t S3Target) client() (*minio.Client, error) {
	ep := t.Endpoint
	if ep == "" {
		ep = "s3.amazonaws.com"
	}

	secure := !t.DisableTLS
	if strings.HasPrefix(strings.ToLower(ep), "http://") {
		secure = false
	}

	ep = strings.TrimRight(strings.TrimPrefix(strings.TrimPrefix(ep, "https://"), "http://"), "/")

	tr := http.DefaultTransport.(*http.Transport).Clone()
	if t.SkipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // user opted in for self-signed S3
	}

	return minio.New(ep, &minio.Options{
		Creds:     credentials.NewStaticV4(t.AccessKey, t.SecretKey, ""),
		Secure:    secure,
		Region:    t.Region,
		Transport: tr,
	})
}

// Upload stores a bundle and keeps only the newest `keep` bundles.
func (t S3Target) Upload(ctx context.Context, name string, data []byte, keep int) error {
	c, err := t.client()
	if err != nil {
		return err
	}

	if _, err := c.PutObject(ctx, t.Bucket, s3Dir+name, bytes.NewReader(data), int64(len(data)),
		minio.PutObjectOptions{ContentType: "application/octet-stream"}); err != nil {
		return err
	}

	list, err := t.List(ctx)
	if err != nil || keep <= 0 || len(list) <= keep {
		return err
	}

	for _, old := range list[keep:] {
		_ = c.RemoveObject(ctx, t.Bucket, s3Dir+old.Name, minio.RemoveObjectOptions{})
	}

	return nil
}

type Listed struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

// List returns bundles, newest first.
func (t S3Target) List(ctx context.Context) ([]Listed, error) {
	c, err := t.client()
	if err != nil {
		return nil, err
	}

	var out []Listed

	for obj := range c.ListObjects(ctx, t.Bucket, minio.ListObjectsOptions{Prefix: s3Dir}) {
		if obj.Err != nil {
			return nil, obj.Err
		}

		n := strings.TrimPrefix(obj.Key, s3Dir)
		if strings.HasSuffix(n, ".bundle") {
			out = append(out, Listed{Name: n, Size: obj.Size, Modified: obj.LastModified})
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Modified.After(out[j].Modified) })

	return out, nil
}

func (t S3Target) Download(ctx context.Context, name string) ([]byte, error) {
	if strings.ContainsAny(name, "/\\") {
		return nil, errors.New("bad bundle name")
	}

	c, err := t.client()
	if err != nil {
		return nil, err
	}

	obj, err := c.GetObject(ctx, t.Bucket, s3Dir+name, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer obj.Close()

	return io.ReadAll(io.LimitReader(obj, 1<<30))
}

// ActiveHost is written by every running server so a restore can warn when
// the old VM is still active.
type ActiveHost struct {
	Host      string    `json:"host"`
	InstallID string    `json:"installId"`
	At        time.Time `json:"at"`
	Version   string    `json:"version"`
}

func (t S3Target) WriteActiveHost(ctx context.Context, installID string) error {
	c, err := t.client()
	if err != nil {
		return err
	}

	host, _ := os.Hostname()
	b, _ := json.Marshal(ActiveHost{Host: host, InstallID: installID, At: time.Now().UTC(), Version: product.Version})

	_, err = c.PutObject(ctx, t.Bucket, s3Dir+"active-host.json", bytes.NewReader(b), int64(len(b)),
		minio.PutObjectOptions{ContentType: "application/json"})

	return err
}

func (t S3Target) ReadActiveHost(ctx context.Context) (*ActiveHost, error) {
	c, err := t.client()
	if err != nil {
		return nil, err
	}

	obj, err := c.GetObject(ctx, t.Bucket, s3Dir+"active-host.json", minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer obj.Close()

	var a ActiveHost
	if err := json.NewDecoder(obj).Decode(&a); err != nil {
		var me minio.ErrorResponse
		if errors.As(err, &me) && me.Code == "NoSuchKey" {
			return nil, nil
		}

		return nil, err
	}

	return &a, nil
}

// Check verifies the bucket is reachable with these credentials.
func (t S3Target) Check(ctx context.Context) error {
	c, err := t.client()
	if err != nil {
		return err
	}

	ok, err := c.BucketExists(ctx, t.Bucket)
	if err != nil {
		return err
	}

	if !ok {
		return errors.New("bucket " + t.Bucket + " does not exist")
	}

	return nil
}
