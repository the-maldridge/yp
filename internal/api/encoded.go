package api

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"sync"

	"svc/internal/catalog"
	"svc/internal/model"
)

// maxEncoded bounds the encoded-response cache; it is wiped when exceeded.
const maxEncoded = 1024

// encoded is one query result serialized once, plain and gzipped, and served
// to every client that asks for that version.
type encoded struct {
	ver   uint64
	once  sync.Once
	plain []byte
	gz    []byte
}

// encodedCache avoids encoding a large result once per watcher: a service
// that runs on 8000 nodes is over a megabyte of JSON and is requested by
// every one of those nodes each time it changes.
type encodedCache struct {
	mu sync.Mutex
	m  map[catalog.Query]*encoded
}

// get returns the encoding of res for (q, ver), building it at most once.
func (c *encodedCache) get(q catalog.Query, ver uint64, res []model.Instance) *encoded {
	c.mu.Lock()
	e := c.m[q]
	if e == nil || e.ver != ver {
		if c.m == nil || len(c.m) >= maxEncoded {
			c.m = map[catalog.Query]*encoded{}
		}
		e = &encoded{ver: ver}
		c.m[q] = e
	}
	c.mu.Unlock()

	e.once.Do(func() {
		e.plain, _ = json.Marshal(servicesResponse{Index: ver, Instances: res})
		e.plain = append(e.plain, '\n')
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		zw.Write(e.plain)
		zw.Close()
		e.gz = buf.Bytes()
	})
	return e
}
