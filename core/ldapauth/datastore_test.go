package ldapauth

import (
	"context"

	"github.com/navidrome/navidrome/model"
)

// failingPropertyRepo always errors, exercising the unhappy paths of identity mapping.
type failingPropertyRepo struct{}

func (failingPropertyRepo) Put(context.Context, string, string) error {
	return model.ErrNotFound
}
func (failingPropertyRepo) Get(context.Context, string) (string, error) {
	return "", model.ErrNotFound
}
func (failingPropertyRepo) Delete(context.Context, string) error { return model.ErrNotFound }
func (failingPropertyRepo) DefaultGet(context.Context, string, string) (string, error) {
	return "", model.ErrNotFound
}

// failingDataStore wraps a real store but makes every property lookup fail.
type failingDataStore struct {
	model.DataStore
}

func (f *failingDataStore) Property() model.PropertyRepository { return failingPropertyRepo{} }
