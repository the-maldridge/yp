package api

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"sync"

	"github.com/the-maldridge/yp/internal/catalog"
)

// maxEncoded bounds the encoded-response cache; it is wiped when exceeded.
const maxEncoded = 1024

// minGzip is the size below which gzipping a delta does not make it smaller.
const minGzip = 1024

// encoded is one answer serialized once, plain and gzipped, and served to every
// client that asks for it. gz is nil if it is not worth having.
type encoded struct {
	once  sync.Once
	plain []byte
	gz    []byte
}

func (e *encoded) build(v any, gzipFrom int) {
	e.plain, _ = json.Marshal(v)
	e.plain = append(e.plain, '\n')
	if len(e.plain) < gzipFrom {
		return
	}
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	zw.Write(e.plain)
	zw.Close()
	e.gz = buf.Bytes()
}

// encodedVersion holds the encodings that lead to one version of a result: the
// whole of it, and the difference from each version that watchers held.
type encodedVersion struct {
	ver   uint64
	whole encoded
	since map[uint64]*encoded
}

// encodedCache avoids encoding a large result once per watcher: a service
// that runs on 8000 nodes is over a megabyte of JSON and is requested by
// every one of those nodes when it joins or changes server.
type encodedCache struct {
	mu sync.Mutex
	m  map[catalog.Query]*encodedVersion
}

// version returns the entry for (q, ver). The caller holds c.mu.
func (c *encodedCache) version(q catalog.Query, ver uint64) *encodedVersion {
	v := c.m[q]
	if v == nil || v.ver != ver {
		if c.m == nil || len(c.m) >= maxEncoded {
			c.m = map[catalog.Query]*encodedVersion{}
		}
		v = &encodedVersion{ver: ver, since: map[uint64]*encoded{}}
		c.m[q] = v
	}
	return v
}

// full returns the encoding of the whole result, building it at most once.
func (c *encodedCache) full(q catalog.Query, r *catalog.Result) *encoded {
	c.mu.Lock()
	e := &c.version(q, r.Version).whole
	c.mu.Unlock()
	e.once.Do(func() { e.build(servicesResponse{Index: r.Version, Instances: r.Instances}, 0) })
	return e
}

// delta returns the encoding of what changed since a version that r knows.
func (c *encodedCache) delta(q catalog.Query, r *catalog.Result, since uint64) *encoded {
	c.mu.Lock()
	v := c.version(q, r.Version)
	e := v.since[since]
	if e == nil {
		e = &encoded{}
		v.since[since] = e
	}
	c.mu.Unlock()
	e.once.Do(func() {
		d, _ := r.Since(since)
		e.build(deltaResponse{Index: r.Version, Since: since, Removed: d.Removed, Changed: d.Changed}, minGzip)
	})
	return e
}
