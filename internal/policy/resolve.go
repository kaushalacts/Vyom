package policy

import (
	"context"
	"fmt"

	"github.com/kaushalacts/vyom/internal/providererr"
	"github.com/kaushalacts/vyom/pkg/models"
)

// Getter reads stored policies.
type Getter interface {
	GetPolicy(ctx context.Context, name string) (*models.OptimizationPolicy, error)
}

// Resolve loads a stored policy by name. The default policy falls back to
// the built-in one when it has not been stored; any other missing name is a
// configuration error.
func Resolve(ctx context.Context, db Getter, name string) (models.OptimizationPolicy, error) {
	if name == "" {
		name = DefaultName
	}
	p, err := db.GetPolicy(ctx, name)
	switch {
	case err == nil:
		return *p, nil
	case providererr.Is(err, providererr.KindNotFound) && name == DefaultName:
		return Default(), nil
	case providererr.Is(err, providererr.KindNotFound):
		return models.OptimizationPolicy{}, providererr.Configuration("policy", "Resolve",
			fmt.Sprintf("policy %q does not exist", name))
	default:
		return models.OptimizationPolicy{}, err
	}
}
