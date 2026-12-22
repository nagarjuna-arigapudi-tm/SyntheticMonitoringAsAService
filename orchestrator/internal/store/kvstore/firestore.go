package kvstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/synmon-aas/orchestrator/internal/cloud"
)

// docID maps a store id (which may contain '/', '|', ':') to a fixed-length
// document id valid in Firestore and Cosmos DB. The original id is kept in
// the document for listing.
func docID(id string) string {
	h := sha256.Sum256([]byte(id))
	return hex.EncodeToString(h[:])
}

// FirestoreAPI is the Firestore REST base URL (overridable for tests).
var FirestoreAPI = "https://firestore.googleapis.com"

// Firestore (Native mode) keeps one collection per kind, named
// <Prefix><kind>. Documents hold the original id in "id" and the JSON value
// in "v"; the document's updateTime is the version used for preconditions.
//
//	gcloud firestore databases create --location=<region> --type=firestore-native
//
// Listing orders by the "id" field, which uses Firestore's automatic
// single-field index; no composite index is needed.
type Firestore struct {
	GCP      *cloud.GCP
	Project  string
	Database string // "(default)" if empty
	Prefix   string // collection prefix, e.g. "synmon_"
}

func (f *Firestore) Name() string { return "firestore:" + f.Project + "/" + f.db() }

func (f *Firestore) db() string {
	if f.Database == "" {
		return "(default)"
	}
	return f.Database
}

func (f *Firestore) base() string {
	return fmt.Sprintf("%s/v1/projects/%s/databases/%s/documents", FirestoreAPI, url.PathEscape(f.Project), url.PathEscape(f.db()))
}

func (f *Firestore) coll(kind string) string { return f.Prefix + kind }

type fsDoc struct {
	Name   string `json:"name,omitempty"`
	Fields struct {
		ID struct {
			S string `json:"stringValue"`
		} `json:"id"`
		V struct {
			S string `json:"stringValue"`
		} `json:"v"`
	} `json:"fields"`
	UpdateTime string `json:"updateTime,omitempty"`
}

func (f *Firestore) do(ctx context.Context, method, u string, in, out any) error {
	err := f.GCP.DoJSON(ctx, method, u, in, out)
	var ce *cloud.Error
	if errors.As(err, &ce) {
		switch {
		case ce.Status == 404 || ce.Code == "NOT_FOUND":
			return ErrNotFound
		case ce.Status == 409 || ce.Status == 412 || ce.Code == "FAILED_PRECONDITION" || ce.Code == "ALREADY_EXISTS" || ce.Code == "ABORTED":
			return ErrCondition
		}
	}
	return err
}

func (f *Firestore) Get(ctx context.Context, kind, id string) (Item, error) {
	var d fsDoc
	if err := f.do(ctx, "GET", f.base()+"/"+f.coll(kind)+"/"+docID(id), nil, &d); err != nil {
		return Item{}, err
	}
	return Item{ID: id, Value: []byte(d.Fields.V.S), Version: d.UpdateTime}, nil
}

func precondition(c Cond) string {
	switch {
	case c.IfAbsent:
		return "?currentDocument.exists=false"
	case c.IfVersion != "":
		return "?currentDocument.updateTime=" + url.QueryEscape(c.IfVersion)
	}
	return ""
}

func (f *Firestore) Put(ctx context.Context, kind, id string, v []byte, c Cond) (string, error) {
	var d fsDoc
	d.Fields.ID.S, d.Fields.V.S = id, string(v)
	var out fsDoc
	err := f.do(ctx, "PATCH", f.base()+"/"+f.coll(kind)+"/"+docID(id)+precondition(c), d, &out)
	if errors.Is(err, ErrNotFound) && c.IfVersion != "" {
		return "", ErrCondition
	}
	if err != nil {
		return "", err
	}
	return out.UpdateTime, nil
}

func (f *Firestore) Delete(ctx context.Context, kind, id string, c Cond) error {
	u := f.base() + "/" + f.coll(kind) + "/" + docID(id)
	if c.IfVersion != "" {
		u += precondition(c)
	} else {
		// Firestore deletes of missing documents succeed; we need to know.
		u += "?currentDocument.exists=true"
	}
	err := f.do(ctx, "DELETE", u, nil, nil)
	if c.IfVersion == "" && errors.Is(err, ErrCondition) {
		return ErrNotFound
	}
	if c.IfVersion != "" && errors.Is(err, ErrNotFound) {
		return ErrCondition
	}
	return err
}

func (f *Firestore) List(ctx context.Context, kind, prefix string) ([]Item, error) {
	q := map[string]any{
		"from":    []map[string]string{{"collectionId": f.coll(kind)}},
		"orderBy": []map[string]any{{"field": map[string]string{"fieldPath": "id"}, "direction": "ASCENDING"}},
	}
	if prefix != "" {
		ff := func(op, val string) map[string]any {
			return map[string]any{"fieldFilter": map[string]any{"field": map[string]string{"fieldPath": "id"}, "op": op, "value": map[string]string{"stringValue": val}}}
		}
		q["where"] = map[string]any{"compositeFilter": map[string]any{"op": "AND", "filters": []any{
			ff("GREATER_THAN_OR_EQUAL", prefix), ff("LESS_THAN", prefix+"\uf8ff")}}}
	}
	var rows []struct {
		Document *fsDoc `json:"document"`
	}
	if err := f.do(ctx, "POST", f.base()+":runQuery", map[string]any{"structuredQuery": q}, &rows); err != nil {
		return nil, err
	}
	var out []Item
	for _, r := range rows {
		if r.Document != nil && strings.HasPrefix(r.Document.Fields.ID.S, prefix) {
			out = append(out, Item{ID: r.Document.Fields.ID.S, Value: []byte(r.Document.Fields.V.S), Version: r.Document.UpdateTime})
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (f *Firestore) Ping(ctx context.Context) error {
	// Listing a collection that has no documents is fine; a missing
	// database or project answers 404.
	return f.do(ctx, "GET", f.base()+"/"+f.coll(kConfig)+"?pageSize=1", nil, nil)
}
