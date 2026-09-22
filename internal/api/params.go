package api

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/sblah/torrent-manager/internal/action"
	"github.com/sblah/torrent-manager/internal/model"
	"github.com/sblah/torrent-manager/internal/store"
)

// parseFilter builds a store filter from query parameters. Repeated and
// comma-separated values are both accepted, because both are natural to
// type and to generate.
func parseFilter(q url.Values) (store.Filter, error) {
	f := store.Filter{
		Query:      strings.TrimSpace(q.Get("q")),
		Trackers:   multi(q, "tracker"),
		States:     multi(q, "state"),
		Groups:     multi(q, "group"),
		Categories: multi(q, "category"),
		Tags:       multi(q, "tag"),
		Risks:      multi(q, "risk"),
		ContentKey: strings.TrimSpace(q.Get("content_key")),
		Sort:       q.Get("sort"),
		Cursor:     q.Get("cursor"),
	}
	for _, raw := range multi(q, "instance") {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return f, fmt.Errorf("%w: instance %q is not a number", action.ErrValidation, raw)
		}
		f.Instances = append(f.Instances, id)
	}
	for _, risk := range f.Risks {
		switch risk {
		case model.RiskNone, model.RiskWatch, model.RiskAtRisk, model.RiskBreached:
		default:
			return f, fmt.Errorf("%w: unknown risk %q", action.ErrValidation, risk)
		}
	}
	var err error
	if f.Unregistered, err = optBool(q, "unregistered"); err != nil {
		return f, err
	}
	if f.CrossSeed, err = optBool(q, "cross_seed"); err != nil {
		return f, err
	}
	if f.Stale, err = optBool(q, "stale"); err != nil {
		return f, err
	}
	if f.RatioLT, err = optFloat(q, "ratio_lt"); err != nil {
		return f, err
	}
	if f.RatioGT, err = optFloat(q, "ratio_gt"); err != nil {
		return f, err
	}
	if f.AddedBefore, err = optInt(q, "added_before"); err != nil {
		return f, err
	}
	if f.AddedAfter, err = optInt(q, "added_after"); err != nil {
		return f, err
	}
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			return f, fmt.Errorf("%w: limit must be a positive number", action.ErrValidation)
		}
		f.Limit = n
	}
	return f, nil
}

// multi reads a parameter given either repeatedly or comma-separated.
func multi(q url.Values, key string) []string {
	var out []string
	for _, raw := range q[key] {
		for _, part := range strings.Split(raw, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func optBool(q url.Values, key string) (*bool, error) {
	raw := q.Get(key)
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: %s must be true or false", action.ErrValidation, key)
	}
	return &v, nil
}

func optFloat(q url.Values, key string) (*float64, error) {
	raw := q.Get(key)
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: %s must be a number", action.ErrValidation, key)
	}
	return &v, nil
}

func optInt(q url.Values, key string) (*int64, error) {
	raw := q.Get(key)
	if raw == "" {
		return nil, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: %s must be a number", action.ErrValidation, key)
	}
	return &v, nil
}

// pathRef reads an {instance}/{hash} pair from the route.
func pathRef(r *http.Request) (model.TorrentRef, error) {
	var ref model.TorrentRef
	id, err := strconv.ParseInt(r.PathValue("instance"), 10, 64)
	if err != nil {
		return ref, fmt.Errorf("%w: instance must be a number", action.ErrValidation)
	}
	hash := strings.ToLower(strings.TrimSpace(r.PathValue("hash")))
	if hash == "" {
		return ref, fmt.Errorf("%w: hash is required", action.ErrValidation)
	}
	ref.Instance, ref.Hash = id, hash
	return ref, nil
}

// pathID reads an {id} route value.
func pathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: id must be a number", action.ErrValidation)
	}
	return id, nil
}

// rangeSince turns a range parameter like "7d" or "24h" into a unix cutoff.
func rangeSince(raw string, now int64) (int64, error) {
	if raw == "" {
		raw = "24h"
	}
	unit := raw[len(raw)-1]
	n, err := strconv.ParseInt(raw[:len(raw)-1], 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%w: range must look like 24h, 7d or 4w", action.ErrValidation)
	}
	var secs int64
	switch unit {
	case 'h':
		secs = n * 3600
	case 'd':
		secs = n * 86400
	case 'w':
		secs = n * 604800
	default:
		return 0, fmt.Errorf("%w: range unit must be h, d or w", action.ErrValidation)
	}
	return now - secs, nil
}
