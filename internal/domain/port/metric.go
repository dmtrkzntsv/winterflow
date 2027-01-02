package port

import (
	"context"
	"time"

	"winterflow/internal/domain/command"
	"winterflow/internal/domain/metrics"
)

// MetricRepository stores monitoring samples (metric_samples): tier-1 rows
// written once a minute per server and app, rolled up into coarser tiers and
// pruned per tier. A write never changes a stored (server, app, tier, bucket),
// but for ImportSamples and Rebuild, which replace a coarser row by one of
// more samples: replays and several API replicas are harmless.
type MetricRepository interface {
	// InsertSample writes one tier-1 row for the server (app "") and one per
	// app in apps, in one transaction, at at truncated to the minute. Apps
	// the API does not know on that server are skipped; those with values are
	// answered.
	InsertSample(ctx context.Context, serverID string, at time.Time, server metrics.Values, apps map[string]metrics.Values) (unknownApps []string, err error)
	// Series returns one target's rows of tier since from, oldest first
	// (appID "" is the server itself).
	Series(ctx context.Context, serverID, appID string, tier metrics.Tier, from time.Time) ([]metrics.Bucket, error)
	// AppsSeries returns every app's rows of tier since from, keyed by app.
	AppsSeries(ctx context.Context, serverID string, tier metrics.Tier, from time.Time) (map[string][]metrics.Bucket, error)
	// Rollup builds every closed, missing bucket of each coarser tier from
	// the tier below and reports how many rows it wrote.
	Rollup(ctx context.Context, now time.Time) (int, error)
	// ImportSamples stores rows a server kept while they did not arrive: a
	// minute that is missing, a coarser row that is missing or has fewer
	// samples. Rows that can't be right (metrics.ImportRow.Check) are left
	// out and logged. It answers the apps the server does not have here,
	// whose rows are not stored.
	ImportSamples(ctx context.Context, serverID string, rows []metrics.ImportRow) (unknownApps []string, err error)
	// Rebuild builds one server's closed coarser buckets since since (the one
	// it is in included) from the finer rows again, replaces those with fewer
	// samples, and reports how many rows it wrote.
	Rebuild(ctx context.Context, serverID string, since, now time.Time) (int, error)
	// History answers a page of one server's rows of every tier, by tier,
	// start and app, after after: those whose bucket ends after since and
	// starts at notBefore or later, before through. Rows of apps the server
	// doesn't have (any more, or at the moment) are left out. Encoded as
	// JSON a page's rows are at most maxBytes, but for a single one. next is
	// where the following page begins, nil at the end.
	History(ctx context.Context, serverID string, since, notBefore, through time.Time, after HistoryKey, maxBytes int) (rows []command.HistoryRow, next *HistoryKey, err error)
	// Prune deletes rows past their tier's retention and reports how many.
	Prune(ctx context.Context, now time.Time) (int64, error)
	// Tier1Range returns every target's tier-1 rows in [from, to), ordered
	// by server, app and time: the alert evaluator's warm start. Rows that
	// ImportSamples stored are left out: what is over raises no alert.
	Tier1Range(ctx context.Context, from, to time.Time) ([]metrics.TargetBucket, error)
}
