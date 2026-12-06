package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"

	"cloud.google.com/go/storage"
	"github.com/urandom/on-exercise/internal/state"
)

var errStateObjectNotFound = errors.New("app state object not found")

type stateObject interface {
	Read(context.Context) (io.ReadCloser, int64, error)
	Write(context.Context, []byte, int64) (int64, error)
}

type cloudStateObject struct {
	object *storage.ObjectHandle
}

func (o cloudStateObject) Read(ctx context.Context) (io.ReadCloser, int64, error) {
	r, err := o.object.NewReader(ctx)
	if err != nil {
		if errors.Is(err, storage.ErrObjectNotExist) {
			return nil, 0, errStateObjectNotFound
		}
		return nil, 0, err
	}
	return r, r.Attrs.Generation, nil
}

func writeCondition(generation int64) storage.Conditions {
	if generation == 0 {
		return storage.Conditions{DoesNotExist: true}
	}
	return storage.Conditions{GenerationMatch: generation}
}

func (o cloudStateObject) Write(ctx context.Context, data []byte, generation int64) (int64, error) {
	w := o.object.If(writeCondition(generation)).NewWriter(ctx)
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return 0, err
	}
	if err := w.Close(); err != nil {
		return 0, err
	}
	// Writer.Attrs is populated by Close with the attributes for the exact
	// generation written. A separate Attrs call could observe a later writer.
	return w.Attrs().Generation, nil
}

// GCSStore is the application state adapter backed by one GCS object. Each
// Load reads the current object and its generation; each successful write
// replaces that generation conditionally, preventing a stale run from
// overwriting state written by another run.
type GCSStore struct {
	object     stateObject
	client     *storage.Client
	objectName string
	generation int64
	accounts   []state.Account
}

// NewGCSStore creates a store for a gs://bucket/object URI using Application
// Default Credentials. The caller must close the store when finished.
func NewGCSStore(ctx context.Context, uri string) (*GCSStore, error) {
	bucket, name, err := parseGCSURI(uri)
	if err != nil {
		return nil, err
	}

	client, err := storage.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating GCS client: %w", err)
	}
	return &GCSStore{
		object:     cloudStateObject{object: client.Bucket(bucket).Object(name)},
		client:     client,
		objectName: uri,
	}, nil
}

// ValidateGCSURI validates the gs://bucket/object syntax without contacting GCS.
func ValidateGCSURI(uri string) error {
	_, _, err := parseGCSURI(uri)
	return err
}

func parseGCSURI(raw string) (string, string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", fmt.Errorf("invalid GCS state URI %q: %w", raw, err)
	}
	if u.Scheme != "gs" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", fmt.Errorf("invalid GCS state URI %q: expected gs://BUCKET/OBJECT", raw)
	}
	name := strings.TrimPrefix(u.Path, "/")
	if name == "" || strings.HasSuffix(u.Path, "/") {
		return "", "", fmt.Errorf("invalid GCS state URI %q: object name is required", raw)
	}
	return u.Host, name, nil
}

// Close releases the underlying GCS client. A store created for tests without
// a client has nothing to close.
func (s *GCSStore) Close() error {
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}

// Load reads and validates the current JSON state object. A missing object is
// treated as empty state at generation 0; its first write creates the object
// conditionally. Load may be called again before a later reconciliation to
// refresh state and its generation.
func (s *GCSStore) Load(ctx context.Context) (state.Accounts, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, generation, err := s.object.Read(ctx)
	if errors.Is(err, errStateObjectNotFound) {
		s.accounts = []state.Account{}
		s.generation = 0
		return state.Accounts{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading app state %s: %w", s.objectName, err)
	}
	defer r.Close()

	list, err := decode(r, s.objectName)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []state.Account{}
	}

	s.accounts = list
	s.generation = generation
	accounts := make(state.Accounts, len(list))
	for _, acc := range list {
		acc.Groups = slices.Clone(acc.Groups)
		accounts[acc.EmployeeID] = acc
	}
	return accounts, nil
}

func (s *GCSStore) CreateAccount(ctx context.Context, id state.EmployeeID) error {
	if s.accounts == nil {
		return ErrNotLoaded
	}
	if slices.ContainsFunc(s.accounts, func(acc state.Account) bool { return acc.EmployeeID == id }) {
		return fmt.Errorf("%w: %q", ErrAccountExists, id)
	}
	next := append(slices.Clone(s.accounts), state.Account{EmployeeID: id, Groups: state.Groups{}})
	return s.safeWrite(ctx, next)
}

func (s *GCSStore) SetEnabled(ctx context.Context, id state.EmployeeID, enabled bool) error {
	next, acc, err := s.edit(id)
	if err != nil {
		return err
	}
	acc.Enabled = enabled
	return s.safeWrite(ctx, next)
}

func (s *GCSStore) AddGroup(ctx context.Context, id state.EmployeeID, group state.Group) error {
	next, acc, err := s.edit(id)
	if err != nil {
		return fmt.Errorf("adding group %q: %w", group, err)
	}
	if slices.Contains(acc.Groups, group) {
		return fmt.Errorf("account %q already holds group %q", id, group)
	}
	acc.Groups = append(acc.Groups, group)
	if err := s.safeWrite(ctx, next); err != nil {
		return fmt.Errorf("adding group %q: %w", group, err)
	}
	return nil
}

func (s *GCSStore) RemoveGroup(ctx context.Context, id state.EmployeeID, group state.Group) error {
	next, acc, err := s.edit(id)
	if err != nil {
		return fmt.Errorf("removing group %q: %w", group, err)
	}
	i := slices.Index(acc.Groups, group)
	if i < 0 {
		return fmt.Errorf("account %q does not hold group %q", id, group)
	}
	acc.Groups = slices.Delete(acc.Groups, i, i+1)
	if err := s.safeWrite(ctx, next); err != nil {
		return fmt.Errorf("removing group %q: %w", group, err)
	}
	return nil
}

func (s *GCSStore) edit(id state.EmployeeID) ([]state.Account, *state.Account, error) {
	if s.accounts == nil {
		return nil, nil, ErrNotLoaded
	}
	i := slices.IndexFunc(s.accounts, func(acc state.Account) bool { return acc.EmployeeID == id })
	if i < 0 {
		return nil, nil, fmt.Errorf("%w: %q", ErrAccountNotFound, id)
	}
	next := slices.Clone(s.accounts)
	next[i].Groups = slices.Clone(next[i].Groups)
	return next, &next[i], nil
}

func (s *GCSStore) safeWrite(ctx context.Context, accounts []state.Account) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := encode(accounts)
	if err != nil {
		return err
	}
	if _, err := decode(bytes.NewReader(data), s.objectName); err != nil {
		return fmt.Errorf("refusing to write: %w", err)
	}

	nextGeneration, err := s.object.Write(ctx, data, s.generation)
	if err != nil {
		return fmt.Errorf("writing app state %s at generation %d: %w", s.objectName, s.generation, err)
	}
	if nextGeneration <= s.generation {
		return fmt.Errorf("writing app state %s returned invalid generation %d after %d", s.objectName, nextGeneration, s.generation)
	}
	s.accounts = accounts
	s.generation = nextGeneration
	return nil
}
