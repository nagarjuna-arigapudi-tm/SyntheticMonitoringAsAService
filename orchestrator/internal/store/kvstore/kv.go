// Package kvstore implements the persistence handler on top of a managed
// key-value / document database: Amazon DynamoDB, Google Cloud Firestore or
// Azure Cosmos DB (NoSQL API). Use it when a managed PostgreSQL (RDS / Aurora,
// Cloud SQL / AlloyDB, Azure Database for PostgreSQL) is not wanted; pgstore
// with IAM authentication covers those.
//
// Every backend only has to offer five operations (KV): get, conditional put,
// conditional delete and prefix listing within one "kind" (table partition /
// collection). Atomic state transitions (claiming a run, taking a leadership
// lease, bumping a job version) are compare-and-swap loops on an opaque item
// version, so two orchestrator instances can never both win.
//
// Secondary indexes the store needs (pending runs per center, runs holding a
// lease, the reporting outbox, job names) are kept as small index items.
package kvstore

import (
	"context"
	"errors"
	"sort"
	"strings"
	"sync"
)

var (
	// ErrNotFound: no item with that key.
	ErrNotFound = errors.New("kv: not found")
	// ErrCondition: the put/delete condition did not hold.
	ErrCondition = errors.New("kv: condition failed")
)

// Item is a stored value with its opaque version.
type Item struct {
	ID      string
	Value   []byte
	Version string
}

// Cond restricts a write. The zero value writes unconditionally.
type Cond struct {
	IfAbsent  bool   // only if no item exists
	IfVersion string // only if the item exists with this version
}

// KV is what a backend implements. List returns items whose ID starts with
// prefix, sorted by ID. Delete without condition of a missing item returns
// ErrNotFound.
type KV interface {
	Get(ctx context.Context, kind, id string) (Item, error)
	Put(ctx context.Context, kind, id string, value []byte, c Cond) (version string, err error)
	Delete(ctx context.Context, kind, id string, c Cond) error
	List(ctx context.Context, kind, prefix string) ([]Item, error)
	Ping(ctx context.Context) error
	Name() string
}

// Mem is an in-process KV for tests.
type Mem struct {
	mu sync.Mutex
	m  map[string]map[string]Item
	n  int
}

// NewMem returns an empty in-memory KV.
func NewMem() *Mem { return &Mem{m: map[string]map[string]Item{}} }

func (k *Mem) Name() string { return "memory-kv" }

func (k *Mem) Get(_ context.Context, kind, id string) (Item, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	it, ok := k.m[kind][id]
	if !ok {
		return Item{}, ErrNotFound
	}
	it.Value = append([]byte(nil), it.Value...)
	return it, nil
}

func (k *Mem) check(kind, id string, c Cond) error {
	it, ok := k.m[kind][id]
	if c.IfAbsent && ok {
		return ErrCondition
	}
	if c.IfVersion != "" && (!ok || it.Version != c.IfVersion) {
		return ErrCondition
	}
	return nil
}

func (k *Mem) Put(_ context.Context, kind, id string, v []byte, c Cond) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.check(kind, id, c); err != nil {
		return "", err
	}
	if k.m[kind] == nil {
		k.m[kind] = map[string]Item{}
	}
	k.n++
	ver := "v" + itoa(k.n)
	k.m[kind][id] = Item{ID: id, Value: append([]byte(nil), v...), Version: ver}
	return ver, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func (k *Mem) Delete(_ context.Context, kind, id string, c Cond) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if err := k.check(kind, id, c); err != nil {
		return err
	}
	if _, ok := k.m[kind][id]; !ok {
		return ErrNotFound
	}
	delete(k.m[kind], id)
	return nil
}

func (k *Mem) List(_ context.Context, kind, prefix string) ([]Item, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []Item
	for id, it := range k.m[kind] {
		if strings.HasPrefix(id, prefix) {
			it.Value = append([]byte(nil), it.Value...)
			out = append(out, it)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (k *Mem) Ping(context.Context) error { return nil }
