package kvstore

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/synmon-aas/orchestrator/internal/cloud"
)

// DynamoDB stores everything in one table with a string partition key "pk"
// (the kind) and a string sort key "sk" (the id). Values are JSON strings in
// "v"; "ver" is a random version token used for conditional writes. Reads
// are strongly consistent.
//
//	aws dynamodb create-table --table-name synmon \
//	  --attribute-definitions AttributeName=pk,AttributeType=S AttributeName=sk,AttributeType=S \
//	  --key-schema AttributeName=pk,KeyType=HASH AttributeName=sk,KeyType=RANGE \
//	  --billing-mode PAY_PER_REQUEST --sse-specification Enabled=true,SSEType=KMS
//
// For a DR site use a global table (replicas in the DR region); conditional
// writes then resolve per region, so keep the active leadership in one region
// (the default PreferPrimary behaviour does this).
type DynamoDB struct {
	AWS   *cloud.AWS
	Table string
}

func (d *DynamoDB) Name() string { return "dynamodb:" + d.Table }

type ddbAttr struct {
	S string `json:"S,omitempty"`
}

type ddbItem struct {
	PK  ddbAttr `json:"pk"`
	SK  ddbAttr `json:"sk"`
	V   ddbAttr `json:"v"`
	Ver ddbAttr `json:"ver"`
}

func (d *DynamoDB) call(ctx context.Context, op string, in, out any) error {
	err := d.AWS.CallJSON(ctx, "dynamodb", "DynamoDB_20120810."+op, "1.0", in, out)
	var ce *cloud.Error
	if errors.As(err, &ce) && ce.Code == "ConditionalCheckFailedException" {
		return ErrCondition
	}
	return err
}

func key(kind, id string) map[string]ddbAttr {
	return map[string]ddbAttr{"pk": {S: kind}, "sk": {S: id}}
}

func (d *DynamoDB) Get(ctx context.Context, kind, id string) (Item, error) {
	var out struct {
		Item *ddbItem `json:"Item"`
	}
	if err := d.call(ctx, "GetItem", map[string]any{"TableName": d.Table, "Key": key(kind, id), "ConsistentRead": true}, &out); err != nil {
		return Item{}, err
	}
	if out.Item == nil {
		return Item{}, ErrNotFound
	}
	return Item{ID: id, Value: []byte(out.Item.V.S), Version: out.Item.Ver.S}, nil
}

func condExpr(c Cond, in map[string]any) {
	switch {
	case c.IfAbsent:
		in["ConditionExpression"] = "attribute_not_exists(pk)"
	case c.IfVersion != "":
		in["ConditionExpression"] = "ver = :ver"
		in["ExpressionAttributeValues"] = map[string]ddbAttr{":ver": {S: c.IfVersion}}
	}
}

func (d *DynamoDB) Put(ctx context.Context, kind, id string, v []byte, c Cond) (string, error) {
	ver := newID()
	in := map[string]any{"TableName": d.Table, "Item": ddbItem{PK: ddbAttr{kind}, SK: ddbAttr{id}, V: ddbAttr{string(v)}, Ver: ddbAttr{ver}}}
	condExpr(c, in)
	if err := d.call(ctx, "PutItem", in, nil); err != nil {
		return "", err
	}
	return ver, nil
}

func (d *DynamoDB) Delete(ctx context.Context, kind, id string, c Cond) error {
	in := map[string]any{"TableName": d.Table, "Key": key(kind, id), "ReturnValues": "ALL_OLD"}
	condExpr(c, in)
	var out struct {
		Attributes *ddbItem `json:"Attributes"`
	}
	if err := d.call(ctx, "DeleteItem", in, &out); err != nil {
		return err
	}
	if out.Attributes == nil {
		return ErrNotFound
	}
	return nil
}

func (d *DynamoDB) List(ctx context.Context, kind, prefix string) ([]Item, error) {
	var out []Item
	var start json.RawMessage
	for {
		in := map[string]any{"TableName": d.Table, "ConsistentRead": true}
		if prefix == "" {
			in["KeyConditionExpression"] = "pk = :pk"
			in["ExpressionAttributeValues"] = map[string]ddbAttr{":pk": {S: kind}}
		} else {
			in["KeyConditionExpression"] = "pk = :pk AND begins_with(sk, :p)"
			in["ExpressionAttributeValues"] = map[string]ddbAttr{":pk": {S: kind}, ":p": {S: prefix}}
		}
		if start != nil {
			in["ExclusiveStartKey"] = start
		}
		var page struct {
			Items            []ddbItem       `json:"Items"`
			LastEvaluatedKey json.RawMessage `json:"LastEvaluatedKey"`
		}
		if err := d.call(ctx, "Query", in, &page); err != nil {
			return nil, err
		}
		for _, it := range page.Items {
			out = append(out, Item{ID: it.SK.S, Value: []byte(it.V.S), Version: it.Ver.S})
		}
		if len(page.LastEvaluatedKey) == 0 || string(page.LastEvaluatedKey) == "null" {
			return out, nil // DynamoDB returns sort-key order
		}
		start = page.LastEvaluatedKey
	}
}

func (d *DynamoDB) Ping(ctx context.Context) error {
	return d.call(ctx, "DescribeTable", map[string]string{"TableName": d.Table}, nil)
}
