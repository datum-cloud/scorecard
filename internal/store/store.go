package store

import (
	"context"
	"time"

	"github.com/datum-cloud/scorecard/internal/measure"
)

type Store interface {
	Upsert(ctx context.Context, r measure.Result) error
	Range(ctx context.Context, from, to time.Time) ([]measure.Result, error)
	Close() error
}
