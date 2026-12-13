package kopia

import (
	"context"
	"time"

	"github.com/alcionai/clues"
	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/s3"
	"github.com/kopia/kopia/repo/jsonencoding"

	"github.com/sudoalex-zombie/corso/src/pkg/control/repository"
	"github.com/sudoalex-zombie/corso/src/pkg/storage"
)

const (
	defaultS3Endpoint = "s3.amazonaws.com" // matches kopia's default value
)

func s3BlobStorage(
	ctx context.Context,
	repoOpts repository.Options,
	s storage.Storage,
) (blob.Storage, error) {
	cfg, err := s.ToS3Config()
	if err != nil {
		return nil, clues.StackWC(ctx, err)
	}

	endpoint := defaultS3Endpoint
	if len(cfg.Endpoint) > 0 {
		endpoint = cfg.Endpoint
	}

	// Session tags and custom query params were features of the Alcion Kopia
	// fork. Upstream Kopia doesn't support them; nothing in this fork sets them.
	if len(s.SessionTags) > 0 || len(s.QueryParams) > 0 {
		return nil, clues.NewWC(ctx, "s3 session tags and query params are not supported")
	}

	var roleDuration time.Duration

	if len(s.SessionDuration) > 0 {
		roleDuration, err = time.ParseDuration(s.SessionDuration)
		if err != nil {
			return nil, clues.WrapWC(ctx, err, "parsing s3 role session duration")
		}
	}

	opts := s3.Options{
		BucketName:          cfg.Bucket,
		Endpoint:            endpoint,
		Region:              cfg.Region,
		Prefix:              cfg.Prefix,
		DoNotUseTLS:         cfg.DoNotUseTLS,
		DoNotVerifyTLS:      cfg.DoNotVerifyTLS,
		SessionName:         s.SessionName,
		RoleARN:             s.Role,
		RoleDuration:        jsonencoding.Duration{Duration: roleDuration},
		AccessKeyID:         cfg.AccessKey,
		SecretAccessKey:     cfg.SecretKey,
		SessionToken:        cfg.SessionToken,
		PointInTime:         repoOpts.ViewTimestamp,
	}

	store, err := s3.New(ctx, &opts, false)
	if err != nil {
		return nil, clues.StackWC(ctx, err)
	}

	return store, nil
}
