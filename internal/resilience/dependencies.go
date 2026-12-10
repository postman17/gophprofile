package resilience

import (
	"context"
	"io"

	"github.com/postman17/gophprofile/internal/models"
)

type Repository interface {
	Create(ctx context.Context, avatar *models.Avatar) error
	GetByID(ctx context.Context, id string) (*models.Avatar, error)
	GetActiveByUser(ctx context.Context, userID string) (*models.Avatar, error)
	ListByUser(ctx context.Context, userID string) ([]*models.Avatar, error)
	SoftDelete(ctx context.Context, id, userID string) error
	SetProcessingStatus(ctx context.Context, id string, status models.ProcessingStatus) error
	SetProcessed(ctx context.Context, id string, thumbnails map[string]models.Thumbnail, width, height int) error
	IsEventProcessed(ctx context.Context, eventID string) (bool, error)
	MarkEventProcessed(ctx context.Context, eventID, eventType string) (bool, error)
}
type ProtectedRepository struct {
	repo  Repository
	guard *Guard
}

var _ Repository = (*ProtectedRepository)(nil)

func ProtectRepository(repo Repository, options Options) *ProtectedRepository {
	return &ProtectedRepository{repo: repo, guard: NewGuard("postgres", options)}
}
func (r *ProtectedRepository) Create(ctx context.Context, avatar *models.Avatar) error {
	return callError(ctx, r.guard, func(ctx context.Context) error { return r.repo.Create(ctx, avatar) })
}
func (r *ProtectedRepository) GetByID(ctx context.Context, id string) (*models.Avatar, error) {
	return Call(ctx, r.guard, func(ctx context.Context) (*models.Avatar, error) { return r.repo.GetByID(ctx, id) })
}
func (r *ProtectedRepository) GetActiveByUser(ctx context.Context, userID string) (*models.Avatar, error) {
	return Call(ctx, r.guard, func(ctx context.Context) (*models.Avatar, error) { return r.repo.GetActiveByUser(ctx, userID) })
}
func (r *ProtectedRepository) ListByUser(ctx context.Context, userID string) ([]*models.Avatar, error) {
	return Call(ctx, r.guard, func(ctx context.Context) ([]*models.Avatar, error) { return r.repo.ListByUser(ctx, userID) })
}
func (r *ProtectedRepository) SoftDelete(ctx context.Context, id, userID string) error {
	return callError(ctx, r.guard, func(ctx context.Context) error { return r.repo.SoftDelete(ctx, id, userID) })
}
func (r *ProtectedRepository) SetProcessingStatus(ctx context.Context, id string, status models.ProcessingStatus) error {
	return callError(ctx, r.guard, func(ctx context.Context) error { return r.repo.SetProcessingStatus(ctx, id, status) })
}
func (r *ProtectedRepository) SetProcessed(ctx context.Context, id string, thumbnails map[string]models.Thumbnail, width, height int) error {
	return callError(ctx, r.guard, func(ctx context.Context) error { return r.repo.SetProcessed(ctx, id, thumbnails, width, height) })
}
func (r *ProtectedRepository) IsEventProcessed(ctx context.Context, eventID string) (bool, error) {
	return Call(ctx, r.guard, func(ctx context.Context) (bool, error) { return r.repo.IsEventProcessed(ctx, eventID) })
}
func (r *ProtectedRepository) MarkEventProcessed(ctx context.Context, eventID, eventType string) (bool, error) {
	return Call(ctx, r.guard, func(ctx context.Context) (bool, error) {
		return r.repo.MarkEventProcessed(ctx, eventID, eventType)
	})
}

type Storage interface {
	Put(context.Context, string, string, io.Reader, int64) error
	Get(context.Context, string) (io.ReadCloser, string, error)
	Delete(context.Context, string) error
}
type ProtectedStorage struct {
	storage Storage
	guard   *Guard
}

var _ Storage = (*ProtectedStorage)(nil)

func ProtectStorage(storage Storage, options Options) *ProtectedStorage {
	return &ProtectedStorage{storage: storage, guard: NewGuard("s3", options)}
}
func (s *ProtectedStorage) Put(ctx context.Context, key, contentType string, reader io.Reader, size int64) error {
	return callError(ctx, s.guard, func(ctx context.Context) error { return s.storage.Put(ctx, key, contentType, reader, size) })
}
func (s *ProtectedStorage) Delete(ctx context.Context, key string) error {
	return callError(ctx, s.guard, func(ctx context.Context) error { return s.storage.Delete(ctx, key) })
}
func (s *ProtectedStorage) Get(ctx context.Context, key string) (io.ReadCloser, string, error) {
	ctx, finish, err := s.guard.Begin(ctx)
	if err != nil {
		return nil, "", err
	}
	body, mime, err := s.storage.Get(ctx, key)
	if err != nil {
		finish(err)
		return nil, "", s.guard.Unavailable(err)
	}
	return &guardedReader{ReadCloser: body, finish: finish, guard: s.guard}, mime, nil
}
