package storage

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/nilsmarti/go-dbdumper/config"
)

// S3Client handles interactions with S3 compatible storage
type S3Client struct {
	client               *minio.Client
	bucketName           string
	prefix               string
	keepLast             int
	cleanupEnabled       bool
	objectLockMode       string
	objectLockRetainDays int
}

// NewS3Client creates a new S3 client
func NewS3Client(cfg *config.Config) (*S3Client, error) {
	// Ensure the endpoint doesn't have paths or trailing slashes
	endpoint := cfg.S3Endpoint
	// Remove any protocol prefix if present
	if idx := strings.Index(endpoint, "://"); idx != -1 {
		endpoint = endpoint[idx+3:]
	}
	// Remove any path or trailing slash
	if idx := strings.Index(endpoint, "/"); idx != -1 {
		endpoint = endpoint[:idx]
	}

	// Force path-style bucket URLs for S3-compatible endpoints that require it.
	bucketLookup := minio.BucketLookupAuto
	if cfg.S3ForcePathStyle {
		bucketLookup = minio.BucketLookupPath
	}

	// Initialize minio client
	client, err := minio.New(endpoint, &minio.Options{
		Creds:        credentials.NewStaticV4(cfg.S3AccessKey, cfg.S3SecretKey, ""),
		Secure:       cfg.S3UseSSL,
		Region:       cfg.S3Region,
		BucketLookup: bucketLookup,
	})

	if err != nil {
		return nil, fmt.Errorf("failed to create S3 client: %w", err)
	}

	// Check if bucket exists
	exists, err := client.BucketExists(context.Background(), cfg.S3Bucket)
	if err != nil {
		return nil, fmt.Errorf("failed to check if bucket exists: %w", err)
	}

	if !exists {
		return nil, fmt.Errorf("bucket %s does not exist", cfg.S3Bucket)
	}

	return &S3Client{
		client:               client,
		bucketName:           cfg.S3Bucket,
		prefix:               cfg.BackupPrefix,
		keepLast:             cfg.KeepLast,
		cleanupEnabled:       cfg.CleanupEnabled,
		objectLockMode:       cfg.ObjectLockMode,
		objectLockRetainDays: cfg.ObjectLockRetainUntilDays,
	}, nil
}

// UploadBackup uploads a backup to S3. The object name suffix reflects the
// transformations applied: .sql (plain), .sql.gz (compressed),
// .sql.age (encrypted), .sql.gz.age (compressed + encrypted).
func (s *S3Client) UploadBackup(ctx context.Context, reader io.Reader, dbName, dbType string, compressed, encrypted bool) (string, error) {
	// Create a timestamp for the backup filename
	timestamp := time.Now().UTC().Format("20060102-150405")

	// Build the suffix based on transformations applied.
	suffix := ".sql"
	if compressed {
		suffix = ".sql.gz"
	}
	if encrypted {
		suffix += ".age"
	}
	objName := fmt.Sprintf("%s/%s-%s-%s%s", s.prefix, dbName, dbType, timestamp, suffix)

	// Build upload options, including Object Lock retention if configured.
	opts := minio.PutObjectOptions{
		ContentType:    "application/octet-stream",
		SendContentMd5: true,
	}
	if s.objectLockMode != "" {
		retainUntil := time.Now().UTC().Add(time.Duration(s.objectLockRetainDays) * 24 * time.Hour)
		opts.Mode = minio.RetentionMode(s.objectLockMode)
		opts.RetainUntilDate = retainUntil
		fmt.Printf("Applying Object Lock %s until %s\n", s.objectLockMode, retainUntil.Format(time.RFC3339))
	}

	// Upload the backup
	_, err := s.client.PutObject(ctx, s.bucketName, objName, reader, -1, opts)
	if err != nil {
		return "", fmt.Errorf("failed to upload backup: %w", err)
	}

	// Clean up old backups (only if app-side cleanup is enabled; when Object
	// Lock is in use, retention is enforced server-side and the app should not
	// have delete permissions).
	if s.cleanupEnabled {
		if err := s.cleanupOldBackups(ctx, dbName, dbType); err != nil {
			// Just log the error but don't fail the backup
			fmt.Printf("Warning: failed to cleanup old backups: %v\n", err)
		}
	}

	return objName, nil
}

// cleanupOldBackups removes old backups based on the keepLast setting
func (s *S3Client) cleanupOldBackups(ctx context.Context, dbName, dbType string) error {
	// List all objects with the prefix
	prefix := fmt.Sprintf("%s/%s-%s-", s.prefix, dbName, dbType)

	objectCh := s.client.ListObjects(ctx, s.bucketName, minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: true,
	})

	// Collect all backup objects
	var backups []minio.ObjectInfo
	for object := range objectCh {
		if object.Err != nil {
			return fmt.Errorf("error listing objects: %w", object.Err)
		}
		backups = append(backups, object)
	}

	// Sort backups by last modified time (newest first)
	sort.Slice(backups, func(i, j int) bool {
		return backups[i].LastModified.After(backups[j].LastModified)
	})

	// Keep only the latest N backups
	if len(backups) > s.keepLast {
		for i := s.keepLast; i < len(backups); i++ {
			objName := backups[i].Key
			err := s.client.RemoveObject(ctx, s.bucketName, objName, minio.RemoveObjectOptions{})
			if err != nil {
				return fmt.Errorf("failed to remove old backup %s: %w", objName, err)
			}
			fmt.Printf("Removed old backup: %s\n", objName)
		}
	}

	return nil
}

// ListBackups lists all backups in the bucket with the given prefix
func (s *S3Client) ListBackups(ctx context.Context) ([]string, error) {
	objectCh := s.client.ListObjects(ctx, s.bucketName, minio.ListObjectsOptions{
		Prefix:    s.prefix,
		Recursive: true,
	})

	var backups []string
	for object := range objectCh {
		if object.Err != nil {
			return nil, fmt.Errorf("error listing objects: %w", object.Err)
		}
		backups = append(backups, object.Key)
	}

	return backups, nil
}

// DownloadBackup downloads an object from S3 and returns a reader for its
// contents. The caller should close the reader when done.
func (s *S3Client) DownloadBackup(ctx context.Context, objectName string) (io.ReadCloser, error) {
	obj, err := s.client.GetObject(ctx, s.bucketName, objectName, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to download backup %s: %w", objectName, err)
	}
	return obj, nil
}

// GetLatestBackup returns the object name of the most recently modified backup
// matching the given database name and type. If no backups are found, an error
// is returned.
func (s *S3Client) GetLatestBackup(ctx context.Context, dbName, dbType string) (string, error) {
	prefix := fmt.Sprintf("%s/%s-%s-", s.prefix, dbName, dbType)

	objectCh := s.client.ListObjects(ctx, s.bucketName, minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: true,
	})

	var backups []minio.ObjectInfo
	for object := range objectCh {
		if object.Err != nil {
			return "", fmt.Errorf("error listing objects: %w", object.Err)
		}
		backups = append(backups, object)
	}

	if len(backups) == 0 {
		return "", fmt.Errorf("no backups found for %s/%s with prefix %s", dbName, dbType, prefix)
	}

	// Sort by last modified time (newest first)
	sort.Slice(backups, func(i, j int) bool {
		return backups[i].LastModified.After(backups[j].LastModified)
	})

	return backups[0].Key, nil
}
