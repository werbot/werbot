package recstore

import (
	"context"
	"log/slog"
	"path/filepath"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// Open picks the store: an empty Bucket means the file system under dataDir/recordings, else S3.
// FS suits only a single server replica or a shared RWX volume; several replicas need S3-compatible storage.
// Unusual answers of S3 are counted in reg and logged, its failures only counted there (watchAnswers).
func Open(ctx context.Context, cfg config.RecordingsS3, dataDir string, logger *slog.Logger, reg *metrics.Registry) (store Bucket, kind string, err error) {
	if cfg.Bucket == "" {
		return NewFS(filepath.Join(dataDir, "recordings")), "fs", nil
	}
	s, err := NewS3(ctx, cfg, nil, logger, watchAnswers(reg, logger))
	if err != nil {
		return nil, "", err
	}
	return s, "s3", nil
}
