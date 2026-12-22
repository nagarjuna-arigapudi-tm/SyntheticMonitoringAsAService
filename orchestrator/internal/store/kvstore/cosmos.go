package kvstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/synmon-aas/orchestrator/internal/cloud"
)

// Cosmos stores items in one Azure Cosmos DB for NoSQL container whose
// partition key path is /pk (the kind). Each document is
// {id: sha256(store id), pk: kind, rawId: store id, v: JSON value}; the _etag
// is the version used with If-Match.
//
//	az cosmosdb sql container create --account-name <acct> --resource-group <rg> \
//	  --database-name synmon --name synmon --partition-key-path /pk
//
// Authentication uses Entra ID (workload identity; assign the built-in
// "Cosmos DB Built-in Data Contributor" data-plane role) unless Key is set.
type Cosmos struct {
	Endpoint  string // https://<account>.documents.azure.com
	Database  string
	Container string
	Azure     *cloud.Azure // Entra ID token source (used when Key is empty)
	Key       string       // account primary key (base64); avoid in production
	HC        *http.Client
	now       func() time.Time
}

func (c *Cosmos) Name() string { return "cosmos:" + c.Database + "/" + c.Container }

func (c *Cosmos) collLink() string { return "dbs/" + c.Database + "/colls/" + c.Container }

type cosmosDoc struct {
	ID    string `json:"id"`
	PK    string `json:"pk"`
	RawID string `json:"rawId"`
	V     string `json:"v"`
	ETag  string `json:"_etag,omitempty"`
}

func (c *Cosmos) auth(ctx context.Context, verb, resType, resLink, date string) (string, error) {
	if c.Key != "" {
		key, err := base64.StdEncoding.DecodeString(c.Key)
		if err != nil {
			return "", fmt.Errorf("cosmos key: %w", err)
		}
		h := hmac.New(sha256.New, key)
		h.Write([]byte(strings.ToLower(verb) + "\n" + strings.ToLower(resType) + "\n" + resLink + "\n" + strings.ToLower(date) + "\n\n"))
		return url.QueryEscape("type=master&ver=1.0&sig=" + base64.StdEncoding.EncodeToString(h.Sum(nil))), nil
	}
	tok, err := c.Azure.Token(ctx, "https://cosmos.azure.com/.default")
	if err != nil {
		return "", err
	}
	return url.QueryEscape("type=aad&ver=1.0&sig=" + tok), nil
}

// request sends one REST call; resLink is the resource link signed for auth.
func (c *Cosmos) request(ctx context.Context, verb, path, resType, resLink, kind string, headers map[string]string, body any) (*http.Response, []byte, error) {
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	date := now().UTC().Format(http.TimeFormat)
	a, err := c.auth(ctx, verb, resType, resLink, date)
	if err != nil {
		return nil, nil, err
	}
	var rd *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, verb, strings.TrimRight(c.Endpoint, "/")+"/"+path, rd)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", a)
	req.Header.Set("x-ms-date", date)
	req.Header.Set("x-ms-version", "2018-12-31")
	req.Header.Set("Content-Type", "application/json")
	if kind != "" {
		pk, _ := json.Marshal([]string{kind})
		req.Header.Set("x-ms-documentdb-partitionkey", string(pk))
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	hc := c.HC
	if hc == nil {
		hc = cloud.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	_, err = buf.ReadFrom(resp.Body)
	return resp, buf.Bytes(), err
}

func cosmosErr(resp *http.Response, b []byte) error {
	return &cloud.Error{Status: resp.StatusCode, Message: string(b)}
}

func (c *Cosmos) Get(ctx context.Context, kind, id string) (Item, error) {
	link := c.collLink() + "/docs/" + docID(id)
	resp, b, err := c.request(ctx, "GET", link, "docs", link, kind, nil, nil)
	if err != nil {
		return Item{}, err
	}
	switch resp.StatusCode {
	case 200:
	case 404:
		return Item{}, ErrNotFound
	default:
		return Item{}, cosmosErr(resp, b)
	}
	var d cosmosDoc
	if err := json.Unmarshal(b, &d); err != nil {
		return Item{}, err
	}
	return Item{ID: id, Value: []byte(d.V), Version: d.ETag}, nil
}

func (c *Cosmos) Put(ctx context.Context, kind, id string, v []byte, cond Cond) (string, error) {
	doc := cosmosDoc{ID: docID(id), PK: kind, RawID: id, V: string(v)}
	var resp *http.Response
	var b []byte
	var err error
	switch {
	case cond.IfVersion != "":
		link := c.collLink() + "/docs/" + doc.ID
		resp, b, err = c.request(ctx, "PUT", link, "docs", link, kind, map[string]string{"If-Match": cond.IfVersion}, doc)
	case cond.IfAbsent:
		resp, b, err = c.request(ctx, "POST", c.collLink()+"/docs", "docs", c.collLink(), kind, nil, doc)
	default:
		resp, b, err = c.request(ctx, "POST", c.collLink()+"/docs", "docs", c.collLink(), kind, map[string]string{"x-ms-documentdb-is-upsert": "True"}, doc)
	}
	if err != nil {
		return "", err
	}
	switch resp.StatusCode {
	case 200, 201:
	case 409, 412:
		return "", ErrCondition
	case 404:
		if cond.IfVersion != "" {
			return "", ErrCondition
		}
		return "", cosmosErr(resp, b)
	default:
		return "", cosmosErr(resp, b)
	}
	var out cosmosDoc
	_ = json.Unmarshal(b, &out)
	if out.ETag == "" {
		out.ETag = resp.Header.Get("ETag")
	}
	return out.ETag, nil
}

func (c *Cosmos) Delete(ctx context.Context, kind, id string, cond Cond) error {
	link := c.collLink() + "/docs/" + docID(id)
	h := map[string]string{}
	if cond.IfVersion != "" {
		h["If-Match"] = cond.IfVersion
	}
	resp, b, err := c.request(ctx, "DELETE", link, "docs", link, kind, h, nil)
	if err != nil {
		return err
	}
	switch resp.StatusCode {
	case 200, 204:
		return nil
	case 412:
		return ErrCondition
	case 404:
		if cond.IfVersion != "" {
			return ErrCondition
		}
		return ErrNotFound
	}
	return cosmosErr(resp, b)
}

func (c *Cosmos) List(ctx context.Context, kind, prefix string) ([]Item, error) {
	q := map[string]any{
		"query":      "SELECT * FROM c WHERE c.pk = @pk AND STARTSWITH(c.rawId, @p)",
		"parameters": []map[string]string{{"name": "@pk", "value": kind}, {"name": "@p", "value": prefix}},
	}
	var out []Item
	cont := ""
	for {
		h := map[string]string{"x-ms-documentdb-isquery": "True", "Content-Type": "application/query+json", "x-ms-max-item-count": "1000"}
		if cont != "" {
			h["x-ms-continuation"] = cont
		}
		resp, b, err := c.request(ctx, "POST", c.collLink()+"/docs", "docs", c.collLink(), kind, h, q)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != 200 {
			return nil, cosmosErr(resp, b)
		}
		var page struct {
			Documents []cosmosDoc `json:"Documents"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return nil, err
		}
		for _, d := range page.Documents {
			out = append(out, Item{ID: d.RawID, Value: []byte(d.V), Version: d.ETag})
		}
		if cont = resp.Header.Get("x-ms-continuation"); cont == "" {
			break
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].ID < out[b].ID })
	return out, nil
}

func (c *Cosmos) Ping(ctx context.Context) error {
	link := c.collLink()
	resp, b, err := c.request(ctx, "GET", link, "colls", link, "", nil, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode != 200 {
		return cosmosErr(resp, b)
	}
	return nil
}
