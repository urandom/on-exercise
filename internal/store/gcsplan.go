package store

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	"cloud.google.com/go/storage"
)

type planObjects interface {
	Create(context.Context, string, []byte) error
	Read(context.Context, string) ([]byte, error)
}

type cloudPlanObjects struct {
	bucket *storage.BucketHandle
}

func (o cloudPlanObjects) Create(ctx context.Context, name string, data []byte) error {
	w := o.bucket.Object(name).If(storage.Conditions{DoesNotExist: true}).NewWriter(ctx)
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

func (o cloudPlanObjects) Read(ctx context.Context, name string) ([]byte, error) {
	r, err := o.bucket.Object(name).NewReader(ctx)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

// GCSPlanStore stores immutable plan objects under a GCS object prefix. Each
// plan is created with a generation-match-zero precondition, so an ID can
// never silently replace an existing plan.
type GCSPlanStore struct {
	objects planObjects
	client  *storage.Client
	bucket  string
	prefix  string
}

// NewGCSPlanStore creates a plan store for a gs://BUCKET/PREFIX URI using ADC.
// The caller must close the store when finished.
func NewGCSPlanStore(ctx context.Context, rawPrefix string) (*GCSPlanStore, error) {
	prefix := strings.TrimSuffix(rawPrefix, "/")
	bucket, name, err := parseGCSURI(prefix)
	if err != nil {
		return nil, fmt.Errorf("invalid plan prefix: %w", err)
	}
	client, err := storage.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating GCS plan client: %w", err)
	}
	return &GCSPlanStore{
		objects: cloudPlanObjects{bucket: client.Bucket(bucket)},
		client:  client,
		bucket:  bucket,
		prefix:  name,
	}, nil
}

// ValidateGCSPlanPrefix validates a gs://BUCKET/PREFIX without contacting GCS.
func ValidateGCSPlanPrefix(rawPrefix string) error {
	_, _, err := parseGCSURI(strings.TrimSuffix(rawPrefix, "/"))
	return err
}

// Save creates a new immutable plan object named PREFIX/ID.json.
func (s *GCSPlanStore) Save(ctx context.Context, id string, data []byte) error {
	if err := validatePlanID(id); err != nil {
		return err
	}
	name := s.prefix + "/" + id + ".json"
	if err := s.objects.Create(ctx, name, bytes.Clone(data)); err != nil {
		return fmt.Errorf("creating plan gs://%s/%s: %w", s.bucket, name, err)
	}
	return nil
}

// ObjectURI returns the gs:// URI for an immutable plan ID.
func (s *GCSPlanStore) ObjectURI(id string) (string, error) {
	if err := validatePlanID(id); err != nil {
		return "", err
	}
	return "gs://" + s.bucket + "/" + s.prefix + "/" + id + ".json", nil
}

// Load reads the immutable plan object named PREFIX/ID.json.
func (s *GCSPlanStore) Load(ctx context.Context, id string) ([]byte, error) {
	if err := validatePlanID(id); err != nil {
		return nil, err
	}
	name := s.prefix + "/" + id + ".json"
	data, err := s.objects.Read(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("reading plan gs://%s/%s: %w", s.bucket, name, err)
	}
	return data, nil
}

func (s *GCSPlanStore) Close() error {
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}

// ValidatePlanID validates a plan identifier before it is used as an object name.
func ValidatePlanID(id string) error {
	return validatePlanID(id)
}

func validatePlanID(id string) error {
	if len(id) != 32 {
		return fmt.Errorf("invalid plan ID %q: expected 32 lowercase hexadecimal characters", id)
	}
	for _, r := range id {
		if !('0' <= r && r <= '9') && !('a' <= r && r <= 'f') {
			return fmt.Errorf("invalid plan ID %q: expected 32 lowercase hexadecimal characters", id)
		}
	}
	return nil
}
