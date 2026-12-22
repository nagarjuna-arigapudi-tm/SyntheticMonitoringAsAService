package kvstore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/synmon-aas/orchestrator/internal/cloud"
	"github.com/synmon-aas/orchestrator/internal/model"
	"github.com/synmon-aas/orchestrator/internal/store"
)

// conformance checks the KV contract every backend must meet.
func conformance(t *testing.T, kv KV) {
	ctx := context.Background()
	v1, err := kv.Put(ctx, "run", "a/2", []byte(`"x"`), Cond{IfAbsent: true})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := kv.Put(ctx, "run", "a/2", []byte(`"y"`), Cond{IfAbsent: true}); !errors.Is(err, ErrCondition) {
		t.Fatalf("duplicate create: want ErrCondition, got %v", err)
	}
	it, err := kv.Get(ctx, "run", "a/2")
	if err != nil || string(it.Value) != `"x"` || it.Version != v1 {
		t.Fatalf("get: %v %+v (want version %s)", err, it, v1)
	}
	v2, err := kv.Put(ctx, "run", "a/2", []byte(`"z"`), Cond{IfVersion: v1})
	if err != nil || v2 == v1 {
		t.Fatalf("cas: %v %s", err, v2)
	}
	if _, err := kv.Put(ctx, "run", "a/2", []byte(`"w"`), Cond{IfVersion: v1}); !errors.Is(err, ErrCondition) {
		t.Fatalf("stale cas: want ErrCondition, got %v", err)
	}
	if _, err := kv.Put(ctx, "run", "missing", []byte(`1`), Cond{IfVersion: "nope"}); !errors.Is(err, ErrCondition) {
		t.Fatalf("cas on missing: want ErrCondition, got %v", err)
	}
	for _, id := range []string{"a/1", "a/3", "b/1", "a|x"} {
		if _, err := kv.Put(ctx, "run", id, []byte(`"`+id+`"`), Cond{}); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = kv.Put(ctx, "other", "a/9", []byte(`0`), Cond{})
	items, err := kv.List(ctx, "run", "a/")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, i := range items {
		ids = append(ids, i.ID)
	}
	if strings.Join(ids, ",") != "a/1,a/2,a/3" {
		t.Fatalf("list prefix: %v", ids)
	}
	all, _ := kv.List(ctx, "run", "")
	if len(all) != 5 {
		t.Fatalf("list all: %d", len(all))
	}
	if _, err := kv.Get(ctx, "run", "nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing: %v", err)
	}
	if err := kv.Delete(ctx, "run", "a/2", Cond{IfVersion: v1}); !errors.Is(err, ErrCondition) {
		t.Fatalf("stale delete: %v", err)
	}
	if err := kv.Delete(ctx, "run", "a/2", Cond{IfVersion: v2}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := kv.Delete(ctx, "run", "a/2", Cond{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete missing: %v", err)
	}
	if err := kv.Ping(ctx); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

// storeScenario drives the Store through a claim / heartbeat / complete cycle
// and a contended lease on the given backend.
func storeScenario(t *testing.T, kv KV) {
	ctx := context.Background()
	s := New(kv)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return now })
	j := &model.Job{Name: "health", Type: "api"}
	if err := s.CreateJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateJob(ctx, &model.Job{Name: "health"}); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("duplicate job name: %v", err)
	}
	if got, err := s.GetJob(ctx, "health"); err != nil || got.ID != j.ID {
		t.Fatalf("get by name: %v", err)
	}
	if err := s.UpsertCenter(ctx, &model.Center{Name: "c1", SharedKey: []byte("sealed"), KeyHash: "fp"}); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.GetCenter(ctx, "c1"); string(c.SharedKey) != "sealed" || c.KeyHash != "fp" {
		t.Fatalf("center key not kept: %+v", c)
	}
	r := &model.Run{JobID: j.ID, JobType: "api", Center: "c1", ScheduledAt: now.Add(30 * time.Second), MaxAttempts: 2}
	if created, err := s.CreateRun(ctx, r); !created || err != nil {
		t.Fatalf("create run: %v", err)
	}
	if created, _ := s.CreateRun(ctx, &model.Run{JobID: j.ID, Center: "c1", ScheduledAt: r.ScheduledAt}); created {
		t.Fatal("hand-off not idempotent")
	}
	got, err := s.ClaimRuns(ctx, "c1", "w1", nil, now.Add(time.Minute), 5, now.Add(15*time.Second), now)
	if err != nil || len(got) != 1 || got[0].LeaseToken == "" {
		t.Fatalf("claim: %v %v", err, got)
	}
	if again, _ := s.ClaimRuns(ctx, "c1", "w2", nil, now.Add(time.Minute), 5, now.Add(15*time.Second), now); len(again) != 0 {
		t.Fatal("run claimed twice")
	}
	if err := s.Heartbeat(ctx, r.ID, "wrong", true, now.Add(time.Minute)); !errors.Is(err, store.ErrStaleLease) {
		t.Fatalf("stale heartbeat: %v", err)
	}
	if err := s.CompleteRun(ctx, r.ID, got[0].LeaseToken, model.RunSucceeded, []byte(`{"ok":true}`), ""); err != nil {
		t.Fatal(err)
	}
	if rep, _ := s.PendingReports(ctx, 10); len(rep) != 1 {
		t.Fatalf("outbox: %d", len(rep))
	}
	_ = s.MarkReported(ctx, r.ID, model.ReportDone, "")
	if rep, _ := s.PendingReports(ctx, 10); len(rep) != 0 {
		t.Fatalf("outbox not drained: %d", len(rep))
	}
	// Two instances race for leadership: exactly one wins.
	var wg sync.WaitGroup
	wins := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, ok, err := s.AcquireLease(ctx, "scheduler", fmt.Sprint("inst-", i), "primary", 15*time.Second); err == nil && ok {
				wins <- fmt.Sprint(i)
			}
		}(i)
	}
	wg.Wait()
	close(wins)
	if n := len(wins); n != 1 {
		t.Fatalf("want exactly one leader, got %d", n)
	}
}

func TestMem(t *testing.T) {
	conformance(t, NewMem())
	storeScenario(t, NewMem())
}

// ---------------- DynamoDB fake ----------------

type fakeDynamo struct {
	mu sync.Mutex
	m  map[[2]string]ddbItem
}

func (f *fakeDynamo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !strings.Contains(r.Header.Get("Authorization"), "/dynamodb/aws4_request") || r.Header.Get("Content-Type") != "application/x-amz-json-1.0" {
		http.Error(w, `{"__type":"MissingAuthenticationToken"}`, 400)
		return
	}
	var in struct {
		Key                       map[string]ddbAttr
		Item                      ddbItem
		ConditionExpression       string
		ExpressionAttributeValues map[string]ddbAttr
		KeyConditionExpression    string
		ExclusiveStartKey         map[string]ddbAttr
		ReturnValues              string
	}
	body, _ := io.ReadAll(r.Body)
	json.Unmarshal(body, &in)
	condFail := func() {
		w.WriteHeader(400)
		io.WriteString(w, `{"__type":"com.amazonaws.dynamodb.v20120810#ConditionalCheckFailedException","message":"The conditional request failed"}`)
	}
	check := func(k [2]string) bool {
		cur, ok := f.m[k]
		switch in.ConditionExpression {
		case "attribute_not_exists(pk)":
			return !ok
		case "ver = :ver":
			return ok && cur.Ver.S == in.ExpressionAttributeValues[":ver"].S
		}
		return true
	}
	switch strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "DynamoDB_20120810.") {
	case "GetItem":
		it, ok := f.m[[2]string{in.Key["pk"].S, in.Key["sk"].S}]
		if !ok {
			io.WriteString(w, `{}`)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"Item": it})
	case "PutItem":
		k := [2]string{in.Item.PK.S, in.Item.SK.S}
		if !check(k) {
			condFail()
			return
		}
		f.m[k] = in.Item
		io.WriteString(w, `{}`)
	case "DeleteItem":
		k := [2]string{in.Key["pk"].S, in.Key["sk"].S}
		if !check(k) {
			condFail()
			return
		}
		old, ok := f.m[k]
		delete(f.m, k)
		if ok && in.ReturnValues == "ALL_OLD" {
			json.NewEncoder(w).Encode(map[string]any{"Attributes": old})
			return
		}
		io.WriteString(w, `{}`)
	case "Query":
		pk, p := in.ExpressionAttributeValues[":pk"].S, in.ExpressionAttributeValues[":p"].S
		var items []ddbItem
		for k, v := range f.m {
			if k[0] == pk && strings.HasPrefix(k[1], p) && (in.ExclusiveStartKey == nil || k[1] > in.ExclusiveStartKey["sk"].S) {
				items = append(items, v)
			}
		}
		sort.Slice(items, func(a, b int) bool { return items[a].SK.S < items[b].SK.S })
		out := map[string]any{"Items": items}
		if len(items) > 2 { // force pagination
			out["Items"] = items[:2]
			out["LastEvaluatedKey"] = key(pk, items[1].SK.S)
		}
		json.NewEncoder(w).Encode(out)
	case "DescribeTable":
		io.WriteString(w, `{"Table":{"TableStatus":"ACTIVE"}}`)
	default:
		http.Error(w, "unknown op", 400)
	}
}

func TestDynamoDB(t *testing.T) {
	for _, scenario := range []func(*testing.T, KV){conformance, storeScenario} {
		srv := httptest.NewServer(&fakeDynamo{m: map[[2]string]ddbItem{}})
		aws := cloud.NewAWS(cloud.AWSConfig{Region: "us-east-1", AccessKeyID: "AKID", SecretAccessKey: "s", Endpoints: map[string]string{"dynamodb": srv.URL}}, nil)
		scenario(t, &DynamoDB{AWS: aws, Table: "synmon"})
		srv.Close()
	}
}

// ---------------- Firestore fake ----------------

type fakeFirestore struct {
	mu sync.Mutex
	m  map[string]fsDoc // full document path -> doc
	n  int
}

func fsErr(w http.ResponseWriter, code int, status string) {
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"error":{"code":%d,"status":%q,"message":"x"}}`, code, status)
}

func (f *fakeFirestore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer test-token" {
		fsErr(w, 401, "UNAUTHENTICATED")
		return
	}
	const base = "/v1/projects/p1/databases/(default)/documents"
	path := strings.TrimPrefix(r.URL.Path, base)
	if r.Method == "POST" && path == ":runQuery" {
		var q struct {
			StructuredQuery struct {
				From  []struct{ CollectionID string }
				Where *struct {
					CompositeFilter struct {
						Filters []struct {
							FieldFilter struct {
								Op    string
								Value struct{ StringValue string }
							}
						}
					}
				}
			}
		}
		json.NewDecoder(r.Body).Decode(&q)
		coll := "/" + q.StructuredQuery.From[0].CollectionID + "/"
		lo, hi := "", "\U0010FFFF"
		if q.StructuredQuery.Where != nil {
			for _, ff := range q.StructuredQuery.Where.CompositeFilter.Filters {
				if ff.FieldFilter.Op == "GREATER_THAN_OR_EQUAL" {
					lo = ff.FieldFilter.Value.StringValue
				} else {
					hi = ff.FieldFilter.Value.StringValue
				}
			}
		}
		var rows []map[string]any
		for p, d := range f.m {
			if strings.HasPrefix(p, coll) && d.Fields.ID.S >= lo && d.Fields.ID.S < hi {
				rows = append(rows, map[string]any{"document": d})
			}
		}
		rows = append(rows, map[string]any{"readTime": "x"})
		json.NewEncoder(w).Encode(rows)
		return
	}
	if strings.Count(path, "/") == 1 && r.Method == "GET" { // collection listing (Ping)
		io.WriteString(w, `{}`)
		return
	}
	cur, exists := f.m[path]
	q := r.URL.Query()
	if v := q.Get("currentDocument.exists"); v != "" {
		if v == "false" && exists {
			fsErr(w, 409, "ALREADY_EXISTS")
			return
		}
		if v == "true" && !exists {
			fsErr(w, 404, "NOT_FOUND")
			return
		}
	}
	if v := q.Get("currentDocument.updateTime"); v != "" {
		if !exists {
			fsErr(w, 404, "NOT_FOUND")
			return
		}
		if cur.UpdateTime != v {
			fsErr(w, 400, "FAILED_PRECONDITION")
			return
		}
	}
	switch r.Method {
	case "GET":
		if !exists {
			fsErr(w, 404, "NOT_FOUND")
			return
		}
		json.NewEncoder(w).Encode(cur)
	case "PATCH":
		var d fsDoc
		json.NewDecoder(r.Body).Decode(&d)
		f.n++
		d.Name, d.UpdateTime = "projects/p1/databases/(default)/documents"+path, fmt.Sprintf("2026-12-01T10:00:00.%06dZ", f.n)
		f.m[path] = d
		json.NewEncoder(w).Encode(d)
	case "DELETE":
		delete(f.m, path)
		io.WriteString(w, `{}`)
	}
}

func TestFirestore(t *testing.T) {
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"access_token":"test-token","expires_in":3600}`)
	}))
	defer tokenSrv.Close()
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("GCE_METADATA_HOST", strings.TrimPrefix(tokenSrv.URL, "http://"))
	for _, scenario := range []func(*testing.T, KV){conformance, storeScenario} {
		srv := httptest.NewServer(&fakeFirestore{m: map[string]fsDoc{}})
		old := FirestoreAPI
		FirestoreAPI = srv.URL
		g, err := cloud.NewGCP(nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		scenario(t, &Firestore{GCP: g, Project: "p1", Prefix: "synmon_"})
		FirestoreAPI = old
		srv.Close()
	}
}

// ---------------- Cosmos DB fake ----------------

type fakeCosmos struct {
	mu  sync.Mutex
	key []byte
	m   map[string]cosmosDoc // pk|id
	n   int
}

func (f *fakeCosmos) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	link := strings.TrimPrefix(r.URL.Path, "/")
	resType, resLink := "docs", link
	switch {
	case strings.HasSuffix(link, "/docs"):
		resLink = strings.TrimSuffix(link, "/docs")
	case !strings.Contains(link, "/docs/"):
		resType = "colls"
	}
	// Verify the master-key signature exactly as Cosmos DB does.
	h := hmac.New(sha256.New, f.key)
	h.Write([]byte(strings.ToLower(r.Method) + "\n" + resType + "\n" + resLink + "\n" + strings.ToLower(r.Header.Get("x-ms-date")) + "\n\n"))
	want := "type=master&ver=1.0&sig=" + base64.StdEncoding.EncodeToString(h.Sum(nil))
	if got, _ := url.QueryUnescape(r.Header.Get("Authorization")); got != want {
		w.WriteHeader(401)
		return
	}
	if resType == "colls" {
		io.WriteString(w, `{"id":"synmon"}`)
		return
	}
	var pk []string
	json.Unmarshal([]byte(r.Header.Get("x-ms-documentdb-partitionkey")), &pk)
	save := func(d cosmosDoc, code int) {
		f.n++
		d.ETag = fmt.Sprintf(`"%08d-0000"`, f.n)
		f.m[d.PK+"|"+d.ID] = d
		w.Header().Set("ETag", d.ETag)
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(d)
	}
	if r.Method == "POST" && r.Header.Get("x-ms-documentdb-isquery") == "True" {
		var q struct {
			Parameters []struct{ Name, Value string }
		}
		json.NewDecoder(r.Body).Decode(&q)
		p := map[string]string{}
		for _, x := range q.Parameters {
			p[x.Name] = x.Value
		}
		var docs []cosmosDoc
		for _, d := range f.m {
			if d.PK == p["@pk"] && strings.HasPrefix(d.RawID, p["@p"]) {
				docs = append(docs, d)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"Documents": docs, "_count": len(docs)})
		return
	}
	if r.Method == "POST" {
		var d cosmosDoc
		json.NewDecoder(r.Body).Decode(&d)
		if _, ok := f.m[d.PK+"|"+d.ID]; ok && r.Header.Get("x-ms-documentdb-is-upsert") != "True" {
			w.WriteHeader(409)
			return
		}
		save(d, 201)
		return
	}
	id := link[strings.LastIndex(link, "/")+1:]
	cur, ok := f.m[pk[0]+"|"+id]
	if !ok {
		w.WriteHeader(404)
		return
	}
	if m := r.Header.Get("If-Match"); m != "" && m != cur.ETag {
		w.WriteHeader(412)
		return
	}
	switch r.Method {
	case "GET":
		json.NewEncoder(w).Encode(cur)
	case "PUT":
		var d cosmosDoc
		json.NewDecoder(r.Body).Decode(&d)
		save(d, 200)
	case "DELETE":
		delete(f.m, pk[0]+"|"+id)
		w.WriteHeader(204)
	}
}

func TestCosmos(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	for _, scenario := range []func(*testing.T, KV){conformance, storeScenario} {
		srv := httptest.NewServer(&fakeCosmos{key: key, m: map[string]cosmosDoc{}})
		scenario(t, &Cosmos{Endpoint: srv.URL, Database: "synmon", Container: "synmon", Key: base64.StdEncoding.EncodeToString(key)})
		srv.Close()
	}
}
