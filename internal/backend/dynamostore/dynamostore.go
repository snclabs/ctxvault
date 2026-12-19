//go:build !no_dynamodb

// Package dynamostore stores context mappings in Amazon DynamoDB, or any
// service that implements its JSON API, with a built-in HTTP client.
//
// Tables (names from the configured template), both on-demand capacity:
//
//	<contexts>  pk (S, hash), sk (S, range)
//	            pk "C#<ns>#<id>"  sk "#head"                 head fields
//	            pk "C#<ns>#<id>"  sk "P#<version>#<page>"    chunk list pages
//	            pk "N#<ns>"       sk "<id>"                  head fields, for listing
//	<meta>      pk (S, hash): "schema", "node#<id>", "ns#<name>"
//
// A write stores the pages of the new version, then moves the head with a
// condition that the stored version is older, then removes the pages of the
// previous version.
package dynamostore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/model"
	"github.com/snclabs/ctxvault/internal/naming"
	"github.com/snclabs/ctxvault/internal/version"
)

func init() {
	backend.Register(&backend.Kind{Name: "dynamodb", Aliases: []string{"dynamo"}, New: newStore})
}

const pageRefs = 2000 // chunk lines per page item, well under the 400 KB item limit

type store struct {
	cfg      backend.Config
	endpoint string
	region   string
	creds    credentials
	http     *http.Client
	shared   naming.Layout
	mu       sync.Mutex
	ready    map[string]naming.Layout
}

// newStore reads dynamodb://[access_key:secret_key@]host[:port]?region=eu-west-1&tls=true.
// Host "aws" (or none) means the regional AWS endpoint. Without keys in the
// DSN, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY and AWS_SESSION_TOKEN are used.
func newStore(c backend.Config) (backend.Backend, error) {
	u, err := url.Parse(c.DSN)
	if err != nil || (u.Scheme != "dynamodb" && u.Scheme != "dynamo") {
		return nil, fmt.Errorf("backend %q: dsn must look like dynamodb://aws?region=eu-west-1 or dynamodb://localhost:8000?region=local&tls=false", c.Name)
	}
	q := u.Query()
	region := q.Get("region")
	if region == "" {
		region = os.Getenv("AWS_REGION")
	}
	if region == "" {
		return nil, fmt.Errorf("backend %q: region is required (dsn ?region= or AWS_REGION)", c.Name)
	}
	scheme := "https"
	if q.Get("tls") == "false" {
		scheme = "http"
	}
	endpoint := scheme + "://" + u.Host
	if u.Host == "" || u.Host == "aws" {
		endpoint = "https://dynamodb." + region + ".amazonaws.com"
	}
	cr := credentials{AccessKey: os.Getenv("AWS_ACCESS_KEY_ID"), SecretKey: os.Getenv("AWS_SECRET_ACCESS_KEY"), SessionToken: os.Getenv("AWS_SESSION_TOKEN")}
	if u.User != nil {
		cr.AccessKey = u.User.Username()
		cr.SecretKey, _ = u.User.Password()
		cr.SessionToken = q.Get("session_token")
	}
	if cr.AccessKey == "" || cr.SecretKey == "" {
		return nil, fmt.Errorf("backend %q: no credentials (put them in the DSN or set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY)", c.Name)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if t, err := c.TLS.Config(); err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	} else if t != nil {
		tr.TLSClientConfig = t
	}
	if c.MaxOpen > 0 {
		tr.MaxConnsPerHost = c.MaxOpen
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	s := &store{cfg: c, endpoint: endpoint, region: region, creds: cr, http: &http.Client{Transport: tr, Timeout: timeout}, ready: map[string]naming.Layout{}}
	if s.shared, err = naming.For("dynamodb", c.Template, c.Prefix, "", false); err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	}
	return s, nil
}

// apiError is an error reply of the service.
type apiError struct {
	Type    string `json:"__type"`
	Message string `json:"message"`
	Status  int
}

func (e *apiError) Error() string {
	t := e.Type
	if i := strings.LastIndexByte(t, '#'); i >= 0 {
		t = t[i+1:]
	}
	return fmt.Sprintf("%s (%d): %s", t, e.Status, e.Message)
}

func isType(err error, typ string) bool {
	var ae *apiError
	return errors.As(err, &ae) && strings.HasSuffix(ae.Type, typ)
}

func (s *store) call(ctx context.Context, op string, in any, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint+"/", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-amz-json-1.0")
		req.Header.Set("X-Amz-Target", "DynamoDB_20120810."+op)
		sign(req, body, s.creds, s.region, "dynamodb", time.Now())
		resp, err := s.http.Do(req)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusOK {
			if out != nil && len(data) > 0 {
				return json.Unmarshal(data, out)
			}
			return nil
		}
		ae := &apiError{Status: resp.StatusCode}
		json.Unmarshal(data, ae)
		if ae.Message == "" {
			var alt struct {
				Message string `json:"Message"`
			}
			json.Unmarshal(data, &alt)
			ae.Message = alt.Message
		}
		retry := resp.StatusCode >= 500 || isType(ae, "ThrottlingException") || isType(ae, "ProvisionedThroughputExceededException")
		if !retry || attempt >= 4 {
			return ae
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(50<<attempt) * time.Millisecond):
		}
	}
}

// Attribute value helpers.
type av = map[string]any

func S(v string) av { return av{"S": v} }
func N(v int64) av  { return av{"N": strconv.FormatInt(v, 10)} }
func str(m map[string]av, k string) string {
	if v, ok := m[k]["S"].(string); ok {
		return v
	}
	return ""
}
func num(m map[string]av, k string) int64 {
	if v, ok := m[k]["N"].(string); ok {
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	}
	return 0
}

func (s *store) Layout() map[string]string {
	l := s.shared
	if s.cfg.PerNamespace {
		l, _ = naming.For("dynamodb", s.cfg.Template, s.cfg.Prefix, "<namespace>", true)
	}
	return map[string]string{"endpoint": s.endpoint, "contexts": l.Contexts, "meta": s.shared.Meta + " (also holds nodes)"}
}

func (s *store) Ping(ctx context.Context) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	return s.call(ctx, "DescribeTable", av{"TableName": s.shared.Meta}, nil)
}

func (s *store) Close() error { return nil }

// table makes sure a table exists with the expected key schema, creating it
// (on-demand capacity) with auto_create and waiting until it is active.
func (s *store) table(ctx context.Context, name string, withSort bool) error {
	var desc struct {
		Table struct {
			TableStatus string `json:"TableStatus"`
			KeySchema   []struct {
				AttributeName string `json:"AttributeName"`
				KeyType       string `json:"KeyType"`
			} `json:"KeySchema"`
		} `json:"Table"`
	}
	err := s.call(ctx, "DescribeTable", av{"TableName": name}, &desc)
	if isType(err, "ResourceNotFoundException") {
		if !s.cfg.AutoCreate {
			return fmt.Errorf("backend %q: table %s does not exist and auto_create is off", s.cfg.Name, name)
		}
		attrs := []av{{"AttributeName": "pk", "AttributeType": "S"}}
		keys := []av{{"AttributeName": "pk", "KeyType": "HASH"}}
		if withSort {
			attrs = append(attrs, av{"AttributeName": "sk", "AttributeType": "S"})
			keys = append(keys, av{"AttributeName": "sk", "KeyType": "RANGE"})
		}
		err = s.call(ctx, "CreateTable", av{"TableName": name, "AttributeDefinitions": attrs, "KeySchema": keys, "BillingMode": "PAY_PER_REQUEST",
			"Tags": []av{{"Key": "created-by", "Value": "ctxvault"}}}, nil)
		if err != nil && !isType(err, "ResourceInUseException") {
			return fmt.Errorf("backend %q: creating table %s: %w", s.cfg.Name, name, err)
		}
		for i := 0; i < 120; i++ {
			if err := s.call(ctx, "DescribeTable", av{"TableName": name}, &desc); err == nil && desc.Table.TableStatus == "ACTIVE" {
				break
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("backend %q: table %s did not become active: %w", s.cfg.Name, name, ctx.Err())
			case <-time.After(time.Second):
			}
		}
	} else if err != nil {
		return fmt.Errorf("backend %q: %w", s.cfg.Name, err)
	}
	want := map[string]string{"pk": "HASH"}
	if withSort {
		want["sk"] = "RANGE"
	}
	if len(desc.Table.KeySchema) != len(want) {
		return fmt.Errorf("backend %q: table %s %w (unexpected key schema); set another prefix or template", s.cfg.Name, name, backend.ErrForeignObject)
	}
	for _, k := range desc.Table.KeySchema {
		if want[k.AttributeName] != k.KeyType {
			return fmt.Errorf("backend %q: table %s %w (unexpected key schema); set another prefix or template", s.cfg.Name, name, backend.ErrForeignObject)
		}
	}
	return nil
}

func (s *store) Open(ctx context.Context) error {
	// Creating a table can take a while; allow more than one operation timeout.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := s.table(ctx, s.shared.Meta, false); err != nil {
		return err
	}
	var out struct {
		Item map[string]av `json:"Item"`
	}
	if err := s.call(ctx, "GetItem", av{"TableName": s.shared.Meta, "Key": av{"pk": S("schema")}, "ConsistentRead": true}, &out); err != nil {
		return err
	}
	if out.Item == nil {
		err := s.call(ctx, "PutItem", av{"TableName": s.shared.Meta, "Item": av{"pk": S("schema"), "version": N(version.Schema), "owner": S("ctxvault")},
			"ConditionExpression": "attribute_not_exists(pk)"}, nil)
		if err != nil && !isType(err, "ConditionalCheckFailedException") {
			return err
		}
	} else if str(out.Item, "owner") != "ctxvault" {
		return fmt.Errorf("backend %q: table %s %w", s.cfg.Name, s.shared.Meta, backend.ErrForeignObject)
	} else if v := num(out.Item, "version"); v > version.Schema {
		return fmt.Errorf("backend %q: table %s %w (%d; this build writes %d)", s.cfg.Name, s.shared.Meta, backend.ErrNewerSchema, v, version.Schema)
	}
	if !s.cfg.PerNamespace {
		_, err := s.tables(ctx, "")
		return err
	}
	return nil
}

func (s *store) tables(ctx context.Context, ns string) (string, error) {
	key := ns
	if !s.cfg.PerNamespace {
		key = ""
	}
	s.mu.Lock()
	l, ok := s.ready[key]
	s.mu.Unlock()
	if ok {
		return l.Contexts, nil
	}
	l = s.shared
	if s.cfg.PerNamespace {
		var err error
		if l, err = naming.For("dynamodb", s.cfg.Template, s.cfg.Prefix, ns, true); err != nil {
			return "", err
		}
	}
	tctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	if err := s.table(tctx, l.Contexts, true); err != nil {
		return "", err
	}
	if ns != "" {
		if err := s.call(tctx, "PutItem", av{"TableName": s.shared.Meta, "Item": av{"pk": S("ns#" + ns), "ns": S(ns)}}, nil); err != nil {
			return "", err
		}
	}
	s.mu.Lock()
	s.ready[key] = l
	s.mu.Unlock()
	return l.Contexts, nil
}

func (s *store) Ensure(ctx context.Context, ns string) error {
	_, err := s.tables(ctx, ns)
	if err == nil && !s.cfg.PerNamespace {
		cctx, cancel := backend.Timeout(ctx, s.cfg)
		defer cancel()
		err = s.call(cctx, "PutItem", av{"TableName": s.shared.Meta, "Item": av{"pk": S("ns#" + ns), "ns": S(ns)}}, nil)
	}
	return err
}

func cpk(ns, id string) string { return "C#" + ns + "#" + id }
func npk(ns string) string     { return "N#" + ns }
func pageSK(ver int64, page int) string {
	return fmt.Sprintf("P#%020d#%06d", ver, page)
}

func headItem(m *model.Manifest, pk, sk string, created int64, pages int) av {
	it := av{"pk": S(pk), "sk": S(sk), "ns": S(m.Namespace), "id": S(m.ID), "ver": N(m.Version), "root": S(m.Root), "bytes": N(m.Bytes),
		"count": N(int64(len(m.Refs))), "strategy": S(m.Strategy), "node": S(m.Node), "created_ms": N(created), "updated_ms": N(m.UpdatedMs), "pages": N(int64(pages))}
	if m.ContentType != "" {
		it["ctype"] = S(m.ContentType)
	}
	if len(m.Labels) > 0 {
		b, _ := json.Marshal(m.Labels)
		it["labels"] = S(string(b))
	}
	return it
}

func headOf(it map[string]av) model.Head {
	h := model.Head{Namespace: str(it, "ns"), ID: str(it, "id"), Version: num(it, "ver"), Root: str(it, "root"), Bytes: num(it, "bytes"),
		Chunks: int(num(it, "count")), ContentType: str(it, "ctype"), Strategy: str(it, "strategy"), Node: str(it, "node"),
		CreatedMs: num(it, "created_ms"), UpdatedMs: num(it, "updated_ms")}
	if l := str(it, "labels"); l != "" {
		json.Unmarshal([]byte(l), &h.Labels)
	}
	return h
}

func pack(refs []model.ChunkRef) string {
	var b strings.Builder
	for _, r := range refs {
		b.WriteString(r.Address + " " + strconv.FormatInt(r.Offset, 10) + " " + strconv.FormatInt(r.Size, 10) + "\n")
	}
	return b.String()
}

func unpack(s string, out []model.ChunkRef) ([]model.ChunkRef, error) {
	for _, line := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 3 {
			return nil, fmt.Errorf("malformed chunk list line %q", line)
		}
		off, e1 := strconv.ParseInt(f[1], 10, 64)
		n, e2 := strconv.ParseInt(f[2], 10, 64)
		if e1 != nil || e2 != nil {
			return nil, fmt.Errorf("malformed chunk list line %q", line)
		}
		out = append(out, model.ChunkRef{Address: f[0], Offset: off, Size: n})
	}
	return out, nil
}

// batchWrite applies put or delete requests 25 at a time, resending what
// the service leaves unprocessed.
func (s *store) batchWrite(ctx context.Context, table string, reqs []av) error {
	for i := 0; i < len(reqs); i += 25 {
		pending := reqs[i:min(i+25, len(reqs))]
		for attempt := 0; len(pending) > 0; attempt++ {
			if attempt > 8 {
				return fmt.Errorf("backend %q: %d writes stayed unprocessed", s.cfg.Name, len(pending))
			}
			var out struct {
				Unprocessed map[string][]av `json:"UnprocessedItems"`
			}
			if err := s.call(ctx, "BatchWriteItem", av{"RequestItems": av{table: pending}}, &out); err != nil {
				return err
			}
			pending = out.Unprocessed[table]
			if len(pending) > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Duration(25<<attempt) * time.Millisecond):
				}
			}
		}
	}
	return nil
}

func (s *store) deletePages(ctx context.Context, table, pk string, ver int64, pages int) error {
	var reqs []av
	for p := 0; p < pages; p++ {
		reqs = append(reqs, av{"DeleteRequest": av{"Key": av{"pk": S(pk), "sk": S(pageSK(ver, p))}}})
	}
	return s.batchWrite(ctx, table, reqs)
}

func (s *store) Put(ctx context.Context, m *model.Manifest) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	table, err := s.tables(ctx, m.Namespace)
	if err != nil {
		return err
	}
	pk := cpk(m.Namespace, m.ID)
	var cur struct {
		Item map[string]av `json:"Item"`
	}
	if err := s.call(ctx, "GetItem", av{"TableName": table, "Key": av{"pk": S(pk), "sk": S("#head")}, "ConsistentRead": true}, &cur); err != nil {
		return err
	}
	created := m.CreatedMs
	if cur.Item != nil {
		if num(cur.Item, "ver") >= m.Version {
			return model.ErrStale
		}
		created = num(cur.Item, "created_ms")
	}
	pages := (len(m.Refs) + pageRefs - 1) / pageRefs
	var reqs []av
	for p := 0; p < pages; p++ {
		part := m.Refs[p*pageRefs : min((p+1)*pageRefs, len(m.Refs))]
		reqs = append(reqs, av{"PutRequest": av{"Item": av{"pk": S(pk), "sk": S(pageSK(m.Version, p)), "c": S(pack(part)), "node": S(m.Node)}}})
	}
	if err := s.batchWrite(ctx, table, reqs); err != nil {
		return err
	}
	cond := av{"ConditionExpression": "attribute_not_exists(pk) OR ver < :v", "ExpressionAttributeValues": av{":v": N(m.Version)}}
	put := func(item av) error {
		in := av{"TableName": table, "Item": item}
		for k, v := range cond {
			in[k] = v
		}
		return s.call(ctx, "PutItem", in, nil)
	}
	if err := put(headItem(m, pk, "#head", created, pages)); err != nil {
		s.deletePages(ctx, table, pk, m.Version, pages)
		if isType(err, "ConditionalCheckFailedException") {
			return model.ErrStale
		}
		return err
	}
	if err := put(headItem(m, npk(m.Namespace), m.ID, created, pages)); err != nil && !isType(err, "ConditionalCheckFailedException") {
		return err
	}
	if cur.Item != nil {
		s.deletePages(ctx, table, pk, num(cur.Item, "ver"), int(num(cur.Item, "pages")))
	}
	return nil
}

func (s *store) Get(ctx context.Context, ns, id string) (*model.Manifest, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	table, err := s.tables(ctx, ns)
	if err != nil {
		return nil, err
	}
	pk := cpk(ns, id)
	for attempt := 0; attempt < 3; attempt++ {
		var cur struct {
			Item map[string]av `json:"Item"`
		}
		if err := s.call(ctx, "GetItem", av{"TableName": table, "Key": av{"pk": S(pk), "sk": S("#head")}, "ConsistentRead": true}, &cur); err != nil {
			return nil, err
		}
		if cur.Item == nil {
			return nil, model.ErrNotFound
		}
		m := &model.Manifest{Head: headOf(cur.Item)}
		var start av
		for {
			in := av{"TableName": table, "ConsistentRead": true, "KeyConditionExpression": "pk = :p AND begins_with(sk, :s)",
				"ExpressionAttributeValues": av{":p": S(pk), ":s": S(fmt.Sprintf("P#%020d#", m.Version))}}
			if start != nil {
				in["ExclusiveStartKey"] = start
			}
			var out struct {
				Items []map[string]av `json:"Items"`
				Last  av              `json:"LastEvaluatedKey"`
			}
			if err := s.call(ctx, "Query", in, &out); err != nil {
				return nil, err
			}
			for _, it := range out.Items {
				if m.Refs, err = unpack(str(it, "c"), m.Refs); err != nil {
					return nil, err
				}
			}
			if out.Last == nil {
				break
			}
			start = out.Last
		}
		if len(m.Refs) == m.Chunks {
			return m, nil
		}
	}
	return nil, fmt.Errorf("backend %q: context %s/%s kept changing while it was read", s.cfg.Name, ns, id)
}

func (s *store) Delete(ctx context.Context, ns, id string) (bool, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	table, err := s.tables(ctx, ns)
	if err != nil {
		return false, err
	}
	pk := cpk(ns, id)
	var cur struct {
		Item map[string]av `json:"Item"`
	}
	if err := s.call(ctx, "GetItem", av{"TableName": table, "Key": av{"pk": S(pk), "sk": S("#head")}, "ConsistentRead": true}, &cur); err != nil {
		return false, err
	}
	if cur.Item == nil {
		return false, nil
	}
	if err := s.call(ctx, "DeleteItem", av{"TableName": table, "Key": av{"pk": S(pk), "sk": S("#head")}}, nil); err != nil {
		return false, err
	}
	if err := s.call(ctx, "DeleteItem", av{"TableName": table, "Key": av{"pk": S(npk(ns)), "sk": S(id)}}, nil); err != nil {
		return true, err
	}
	return true, s.deletePages(ctx, table, pk, num(cur.Item, "ver"), int(num(cur.Item, "pages")))
}

func (s *store) List(ctx context.Context, ns, after string, limit int) ([]model.Head, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	table, err := s.tables(ctx, ns)
	if err != nil {
		return nil, err
	}
	in := av{"TableName": table, "KeyConditionExpression": "pk = :p", "ExpressionAttributeValues": av{":p": S(npk(ns))}, "Limit": limit}
	if after != "" {
		in["KeyConditionExpression"] = "pk = :p AND sk > :a"
		in["ExpressionAttributeValues"].(av)[":a"] = S(after)
	}
	var out struct {
		Items []map[string]av `json:"Items"`
	}
	if err := s.call(ctx, "Query", in, &out); err != nil {
		return nil, err
	}
	heads := make([]model.Head, 0, len(out.Items))
	for _, it := range out.Items {
		heads = append(heads, headOf(it))
	}
	return heads, nil
}

func (s *store) Namespaces(ctx context.Context) ([]string, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	var out []string
	var start av
	for {
		in := av{"TableName": s.shared.Meta, "FilterExpression": "begins_with(pk, :n)", "ExpressionAttributeValues": av{":n": S("ns#")}}
		if start != nil {
			in["ExclusiveStartKey"] = start
		}
		var res struct {
			Items []map[string]av `json:"Items"`
			Last  av              `json:"LastEvaluatedKey"`
		}
		if err := s.call(ctx, "Scan", in, &res); err != nil {
			return nil, err
		}
		for _, it := range res.Items {
			out = append(out, str(it, "ns"))
		}
		if res.Last == nil {
			return out, nil
		}
		start = res.Last
	}
}

func (s *store) Refs(ctx context.Context, fn func(string) error) error {
	tables := []string{s.shared.Contexts}
	if s.cfg.PerNamespace {
		tables = nil
		var start av
		for {
			in := av{"TableName": s.shared.Meta, "FilterExpression": "begins_with(pk, :n)", "ExpressionAttributeValues": av{":n": S("ns#")}}
			if start != nil {
				in["ExclusiveStartKey"] = start
			}
			var out struct {
				Items []map[string]av `json:"Items"`
				Last  av              `json:"LastEvaluatedKey"`
			}
			if err := s.call(ctx, "Scan", in, &out); err != nil {
				return err
			}
			for _, it := range out.Items {
				l, err := naming.For("dynamodb", s.cfg.Template, s.cfg.Prefix, str(it, "ns"), true)
				if err != nil {
					return err
				}
				tables = append(tables, l.Contexts)
			}
			if out.Last == nil {
				break
			}
			start = out.Last
		}
	}
	for _, t := range tables {
		var start av
		for {
			in := av{"TableName": t, "FilterExpression": "begins_with(sk, :p)", "ExpressionAttributeValues": av{":p": S("P#")}, "ProjectionExpression": "c"}
			if start != nil {
				in["ExclusiveStartKey"] = start
			}
			var out struct {
				Items []map[string]av `json:"Items"`
				Last  av              `json:"LastEvaluatedKey"`
			}
			if err := s.call(ctx, "Scan", in, &out); err != nil {
				return err
			}
			for _, it := range out.Items {
				refs, err := unpack(str(it, "c"), nil)
				if err != nil {
					return err
				}
				for _, r := range refs {
					if err := fn(r.Address); err != nil {
						return err
					}
				}
			}
			if out.Last == nil {
				break
			}
			start = out.Last
		}
	}
	return nil
}

func (s *store) RegisterNode(ctx context.Context, n model.Node) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	return s.call(ctx, "PutItem", av{"TableName": s.shared.Meta, "Item": av{"pk": S("node#" + n.ID), "url": S(n.URL), "updated_ms": N(n.UpdatedMs)}}, nil)
}

func (s *store) Nodes(ctx context.Context) ([]model.Node, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	var nodes []model.Node
	var start av
	for {
		in := av{"TableName": s.shared.Meta, "FilterExpression": "begins_with(pk, :n)", "ExpressionAttributeValues": av{":n": S("node#")}}
		if start != nil {
			in["ExclusiveStartKey"] = start
		}
		var out struct {
			Items []map[string]av `json:"Items"`
			Last  av              `json:"LastEvaluatedKey"`
		}
		if err := s.call(ctx, "Scan", in, &out); err != nil {
			return nil, err
		}
		for _, it := range out.Items {
			nodes = append(nodes, model.Node{ID: strings.TrimPrefix(str(it, "pk"), "node#"), URL: str(it, "url"), UpdatedMs: num(it, "updated_ms")})
		}
		if out.Last == nil {
			return nodes, nil
		}
		start = out.Last
	}
}
