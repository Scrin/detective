package query

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// CacheSettle is how long after a range ends a cache keeps what was read of it: until then data may still be
// arriving at the backends, late or out of order, and a kept answer would miss it for good.
const CacheSettle = time.Hour

// cacheFormat names the files' format in every key, so a change to it reads nothing written before.
const cacheFormat = "query-cache/1"

// Cache keeps what a history replay reads from a backend on disk, one file a request, so another replay of the same
// period reads it from there and asks the backend nothing. Only requests for ranges that ended before settled are
// kept; failed requests never are. Replays at once may share a directory.
type Cache struct {
	dir     string
	source  string
	settled time.Time

	hits, misses atomic.Int64
}

// NewCache returns a cache in dir, created if need be, for the answers of the backend at source, its URL, so one
// directory can serve several stacks. It keeps requests for ranges that ended before settled.
func NewCache(dir, source string, settled time.Time) (*Cache, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("the query cache: %w", err)
	}
	return &Cache{dir: dir, source: source, settled: settled}, nil
}

// Hits is how many requests the cache answered, and Misses how many it sent to the backend and kept.
func (c *Cache) Hits() int64 {
	if c == nil {
		return 0
	}
	return c.hits.Load()
}

func (c *Cache) Misses() int64 {
	if c == nil {
		return 0
	}
	return c.misses.Load()
}

// cached returns what the request that key describes got, from c when c has it, from fetch otherwise, keeping
// fetch's answer when the request's range ended before c's settled time. A nil c always fetches.
func cached[T any](c *Cache, end time.Time, fetch func() (T, error), key ...any) (T, error) {
	if c == nil || !end.Before(c.settled) {
		return fetch()
	}
	path := c.path(key)
	var v T
	if err := readGob(path, &v); err == nil {
		c.hits.Add(1)
		return v, nil
	}
	v, err := fetch()
	if err != nil {
		return v, err
	}
	c.misses.Add(1)
	if err := writeGob(path, v); err != nil {
		return v, fmt.Errorf("%w: %w (run without it, or free the disk)", errCache, err)
	}
	return v, nil
}

// errCache is a failure of the cache itself, which no smaller request would mend.
var errCache = errors.New("the query cache")

// path is the file of the request key describes, under a directory of its hash's first byte so none grows huge.
func (c *Cache) path(key []any) string {
	var b strings.Builder
	b.WriteString(cacheFormat)
	b.WriteString("\x00")
	b.WriteString(c.source)
	for _, k := range key {
		if t, ok := k.(time.Time); ok {
			k = t.UnixNano()
		}
		fmt.Fprintf(&b, "\x00%v", k)
	}
	sum := sha256.Sum256([]byte(b.String()))
	name := hex.EncodeToString(sum[:16])
	return filepath.Join(c.dir, name[:2], name[2:]+".gob.gz")
}

func readGob(path string, v any) error {
	f, err := os.Open(path) //nolint:gosec // the cache's own file, named by a hash
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	return gob.NewDecoder(zr).Decode(v)
}

// writeGob writes v to path through a temporary file, so a replay reading the same directory at once never sees
// half a file.
func writeGob(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	zw, _ := gzip.NewWriterLevel(tmp, gzip.BestSpeed)
	err = gob.NewEncoder(zw).Encode(v)
	if err = errors.Join(err, zw.Close(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// cachedSeries is a range query's series as the cache keeps them: times in Unix milliseconds, each but the first as
// the difference from the one before, which compresses well. Key is what merges a series across chunks.
type cachedSeries struct {
	Key    string
	Labels map[string]string
	Times  []int64
	Values []float64
}

func newCachedSeries(key string, labels map[string]string, points []Point) cachedSeries {
	s := cachedSeries{Key: key, Labels: labels, Times: make([]int64, len(points)), Values: make([]float64, len(points))}
	var prev int64
	for i, p := range points {
		ms := p.T.UnixMilli()
		s.Times[i], s.Values[i], prev = ms-prev, p.V, ms
	}
	return s
}

// mergeInto adds s's points to the series in merged under its key.
func (s cachedSeries) mergeInto(merged map[string]*Series) {
	m := merged[s.Key]
	if m == nil {
		m = &Series{Labels: s.Labels}
		merged[s.Key] = m
	}
	var ms int64
	for i, d := range s.Times {
		if i >= len(s.Values) {
			break
		}
		ms += d
		m.Points = append(m.Points, Point{T: time.UnixMilli(ms), V: s.Values[i]})
	}
}
