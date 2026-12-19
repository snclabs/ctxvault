//go:build !no_mongodb

// Package mongostore stores context mappings in MongoDB and the services
// that speak its protocol.
//
// Collections (names from the configured template, in the database named by
// schema, or the database of the connection string, or "ctxvault"):
//
//	<contexts>  one document per context, _id "<ns>/<id>": head fields and
//	            "map", the whole address list as one value (package chunkmap)
//	<meta>      {_id: "schema", version}, {_id: "ns:<name>"}
//	<nodes>     {_id: node id, url, updated_ms}
//
// A write replaces the document only when the stored version is older; the
// version check and the replacement are one operation.
package mongostore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/x/mongo/driver/connstring"

	"github.com/snclabs/ctxvault/internal/backend"
	"github.com/snclabs/ctxvault/internal/chunkmap"
	"github.com/snclabs/ctxvault/internal/model"
	"github.com/snclabs/ctxvault/internal/naming"
	"github.com/snclabs/ctxvault/internal/version"
)

func init() {
	backend.Register(&backend.Kind{
		Name: "mongodb", Aliases: []string{"mongo", "documentdb", "cosmosdb-mongo", "ferretdb"},
		Module: "go.mongodb.org/mongo-driver/v2",
		New:    newStore,
	})
}

type store struct {
	cfg    backend.Config
	client *mongo.Client
	db     *mongo.Database
	shared naming.Layout
	mu     sync.Mutex
	ready  map[string]naming.Layout
}

type ctxDoc struct {
	ID       string            `bson:"_id"`
	NS       string            `bson:"ns"`
	CtxID    string            `bson:"id"`
	Ver      int64             `bson:"ver"`
	Root     string            `bson:"root"`
	Bytes    int64             `bson:"bytes"`
	Count    int               `bson:"count"`
	CType    string            `bson:"ctype,omitempty"`
	Strategy string            `bson:"strategy"`
	Node     string            `bson:"node"`
	Labels   map[string]string `bson:"labels,omitempty"`
	Created  int64             `bson:"created_ms"`
	Updated  int64             `bson:"updated_ms"`
	Map      string            `bson:"map"`
}

func newStore(c backend.Config) (backend.Backend, error) {
	cs, err := connstring.ParseAndValidate(c.DSN)
	if err != nil {
		return nil, fmt.Errorf("backend %q: dsn: %v", c.Name, err)
	}
	opts := options.Client().ApplyURI(c.DSN)
	if t, err := c.TLS.Config(); err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	} else if t != nil {
		opts.SetTLSConfig(t)
	}
	if c.MaxOpen > 0 {
		opts.SetMaxPoolSize(uint64(c.MaxOpen))
	}
	if c.Timeout > 0 {
		opts.SetConnectTimeout(c.Timeout).SetServerSelectionTimeout(c.Timeout)
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	}
	dbName := c.Schema
	if dbName == "" {
		dbName = cs.Database
	}
	if dbName == "" {
		dbName = "ctxvault"
	}
	s := &store{cfg: c, client: client, db: client.Database(dbName), ready: map[string]naming.Layout{}}
	if s.shared, err = naming.For("mongodb", c.Template, c.Prefix, "", false); err != nil {
		return nil, fmt.Errorf("backend %q: %w", c.Name, err)
	}
	return s, nil
}

func (s *store) Layout() map[string]string {
	l := s.shared
	if s.cfg.PerNamespace {
		l, _ = naming.For("mongodb", s.cfg.Template, s.cfg.Prefix, "<namespace>", true)
	}
	return map[string]string{"database": s.db.Name(), "contexts": l.Contexts, "meta": s.shared.Meta, "nodes": s.shared.Nodes}
}

func (s *store) Ping(ctx context.Context) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	return s.client.Ping(ctx, nil)
}

func (s *store) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.client.Disconnect(ctx)
}

func (s *store) exists(ctx context.Context, name string) (bool, error) {
	names, err := s.db.ListCollectionNames(ctx, bson.D{{Key: "name", Value: name}})
	return len(names) > 0, err
}

// collection makes sure a collection exists (creating it with auto_create).
func (s *store) collection(ctx context.Context, name string) error {
	ok, err := s.exists(ctx, name)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	if !s.cfg.AutoCreate {
		return fmt.Errorf("backend %q: collection %s does not exist and auto_create is off", s.cfg.Name, name)
	}
	err = s.db.CreateCollection(ctx, name)
	if err != nil && !strings.Contains(err.Error(), "already exists") && !strings.Contains(err.Error(), "NamespaceExists") {
		return fmt.Errorf("backend %q: creating collection %s: %w", s.cfg.Name, name, err)
	}
	return nil
}

func (s *store) Open(ctx context.Context) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	if err := s.client.Ping(ctx, nil); err != nil {
		return fmt.Errorf("backend %q: cannot connect to %s: %w", s.cfg.Name, backend.RedactDSN(s.cfg.DSN), err)
	}
	for _, c := range []string{s.shared.Meta, s.shared.Nodes} {
		if err := s.collection(ctx, c); err != nil {
			return err
		}
	}
	meta := s.db.Collection(s.shared.Meta)
	var doc struct {
		Version int    `bson:"version"`
		Owner   string `bson:"owner"`
	}
	err := meta.FindOne(ctx, bson.D{{Key: "_id", Value: "schema"}}).Decode(&doc)
	switch {
	case errors.Is(err, mongo.ErrNoDocuments):
		n, cerr := meta.CountDocuments(ctx, bson.D{})
		if cerr != nil {
			return cerr
		}
		if n > 0 {
			return fmt.Errorf("backend %q: collection %s %w; set another prefix or template", s.cfg.Name, s.shared.Meta, backend.ErrForeignObject)
		}
		_, err = meta.InsertOne(ctx, bson.D{{Key: "_id", Value: "schema"}, {Key: "version", Value: version.Schema}, {Key: "owner", Value: "ctxvault"}})
		if err != nil && !mongo.IsDuplicateKeyError(err) {
			return err
		}
	case err != nil:
		return err
	case doc.Owner != "ctxvault":
		return fmt.Errorf("backend %q: collection %s %w; set another prefix or template", s.cfg.Name, s.shared.Meta, backend.ErrForeignObject)
	case doc.Version > version.Schema:
		return fmt.Errorf("backend %q: collection %s %w (%d; this build writes %d)", s.cfg.Name, s.shared.Meta, backend.ErrNewerSchema, doc.Version, version.Schema)
	case doc.Version < version.Schema:
		return fmt.Errorf("backend %q: collection %s %w (%d; this build writes %d): export with the earlier release and import here, or use another prefix", s.cfg.Name, s.shared.Meta, backend.ErrOlderSchema, doc.Version, version.Schema)
	}
	if !s.cfg.PerNamespace {
		_, err := s.contexts(ctx, "")
		return err
	}
	return nil
}

// contexts returns the contexts collection of a namespace, creating it and
// its index once.
func (s *store) contexts(ctx context.Context, ns string) (*mongo.Collection, error) {
	key := ns
	if !s.cfg.PerNamespace {
		key = ""
	}
	s.mu.Lock()
	l, ok := s.ready[key]
	s.mu.Unlock()
	if ok {
		return s.db.Collection(l.Contexts), nil
	}
	l = s.shared
	if s.cfg.PerNamespace {
		var err error
		if l, err = naming.For("mongodb", s.cfg.Template, s.cfg.Prefix, ns, true); err != nil {
			return nil, err
		}
	}
	if err := s.collection(ctx, l.Contexts); err != nil {
		return nil, err
	}
	coll := s.db.Collection(l.Contexts)
	if s.cfg.AutoCreate {
		_, err := coll.Indexes().CreateMany(ctx, []mongo.IndexModel{
			{Keys: bson.D{{Key: "ns", Value: 1}, {Key: "id", Value: 1}}, Options: options.Index().SetName(l.Index).SetUnique(true)},
		})
		if err != nil {
			return nil, fmt.Errorf("backend %q: creating indexes on %s: %w", s.cfg.Name, l.Contexts, err)
		}
	}
	if ns != "" {
		_, err := s.db.Collection(s.shared.Meta).UpdateOne(ctx, bson.D{{Key: "_id", Value: "ns:" + ns}},
			bson.D{{Key: "$set", Value: bson.D{{Key: "ns", Value: ns}}}}, options.UpdateOne().SetUpsert(true))
		if err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	s.ready[key] = l
	s.mu.Unlock()
	return coll, nil
}

func (s *store) Ensure(ctx context.Context, ns string) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	_, err := s.contexts(ctx, ns)
	if err == nil && !s.cfg.PerNamespace {
		_, err = s.db.Collection(s.shared.Meta).UpdateOne(ctx, bson.D{{Key: "_id", Value: "ns:" + ns}},
			bson.D{{Key: "$set", Value: bson.D{{Key: "ns", Value: ns}}}}, options.UpdateOne().SetUpsert(true))
	}
	return err
}

func docID(ns, id string) string { return ns + "/" + id }

func (s *store) Put(ctx context.Context, m *model.Manifest) (err error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	coll, err := s.contexts(ctx, m.Namespace)
	if err != nil {
		return err
	}
	d := ctxDoc{ID: docID(m.Namespace, m.ID), NS: m.Namespace, CtxID: m.ID, Ver: m.Version, Root: m.Root, Bytes: m.Bytes, Count: len(m.Refs),
		CType: m.ContentType, Strategy: m.Strategy, Node: m.Node, Labels: m.Labels, Created: m.CreatedMs, Updated: m.UpdatedMs}
	if d.Map, err = chunkmap.Text(m.Refs, m.Marks); err != nil {
		return err
	}
	// Keep the creation time of an existing document.
	var prev struct {
		Created int64 `bson:"created_ms"`
	}
	if err := coll.FindOne(ctx, bson.D{{Key: "_id", Value: d.ID}}, options.FindOne().SetProjection(bson.D{{Key: "created_ms", Value: 1}})).Decode(&prev); err == nil && prev.Created > 0 {
		d.Created = prev.Created
	}
	_, err = coll.ReplaceOne(ctx, bson.D{{Key: "_id", Value: d.ID}, {Key: "ver", Value: bson.D{{Key: "$lt", Value: m.Version}}}}, d, options.Replace().SetUpsert(true))
	if mongo.IsDuplicateKeyError(err) {
		// The filter did not match an existing document, so the upsert tried
		// to insert a second one with the same _id: the stored version is newer.
		return model.ErrStale
	}
	return err
}

func toHead(d *ctxDoc) model.Head {
	return model.Head{Namespace: d.NS, ID: d.CtxID, Version: d.Ver, Root: d.Root, Bytes: d.Bytes, Chunks: d.Count, ContentType: d.CType,
		Strategy: d.Strategy, Node: d.Node, Labels: d.Labels, CreatedMs: d.Created, UpdatedMs: d.Updated}
}

func (s *store) Get(ctx context.Context, ns, id string) (*model.Manifest, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	coll, err := s.contexts(ctx, ns)
	if err != nil {
		return nil, err
	}
	var d ctxDoc
	err = coll.FindOne(ctx, bson.D{{Key: "_id", Value: docID(ns, id)}}).Decode(&d)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return nil, model.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	refs, marks, err := chunkmap.DecodeText(d.Map, d.Bytes)
	if err != nil {
		return nil, fmt.Errorf("backend %q: context %s/%s: %w", s.cfg.Name, ns, id, err)
	}
	return &model.Manifest{Head: toHead(&d), Refs: refs, Marks: marks}, nil
}

func (s *store) Delete(ctx context.Context, ns, id string) (bool, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	coll, err := s.contexts(ctx, ns)
	if err != nil {
		return false, err
	}
	res, err := coll.DeleteOne(ctx, bson.D{{Key: "_id", Value: docID(ns, id)}})
	if err != nil {
		return false, err
	}
	return res.DeletedCount > 0, nil
}

// Scan streams every document of a namespace with one query.
func (s *store) Scan(ctx context.Context, ns string, fn func(*model.Manifest) error) error {
	coll, err := s.contexts(ctx, ns)
	if err != nil {
		return err
	}
	cur, err := coll.Find(ctx, bson.D{{Key: "ns", Value: ns}}, options.Find().SetSort(bson.D{{Key: "id", Value: 1}}))
	if err != nil {
		return err
	}
	defer cur.Close(ctx)
	for cur.Next(ctx) {
		var d ctxDoc
		if err := cur.Decode(&d); err != nil {
			return err
		}
		refs, marks, err := chunkmap.DecodeText(d.Map, d.Bytes)
		if err != nil {
			return fmt.Errorf("backend %q: context %s/%s: %w", s.cfg.Name, ns, d.CtxID, err)
		}
		if err := fn(&model.Manifest{Head: toHead(&d), Refs: refs, Marks: marks}); err != nil {
			return err
		}
	}
	return cur.Err()
}

func (s *store) List(ctx context.Context, ns, after string, limit int) ([]model.Head, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	coll, err := s.contexts(ctx, ns)
	if err != nil {
		return nil, err
	}
	cur, err := coll.Find(ctx, bson.D{{Key: "ns", Value: ns}, {Key: "id", Value: bson.D{{Key: "$gt", Value: after}}}},
		options.Find().SetSort(bson.D{{Key: "id", Value: 1}}).SetLimit(int64(limit)).SetProjection(bson.D{{Key: "map", Value: 0}}))
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []model.Head
	for cur.Next(ctx) {
		var d ctxDoc
		if err := cur.Decode(&d); err != nil {
			return nil, err
		}
		out = append(out, toHead(&d))
	}
	return out, cur.Err()
}

func (s *store) Namespaces(ctx context.Context) ([]string, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	cur, err := s.db.Collection(s.shared.Meta).Find(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$regex", Value: "^ns:"}}}})
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []string
	for cur.Next(ctx) {
		var d struct {
			NS string `bson:"ns"`
		}
		if cur.Decode(&d) == nil && d.NS != "" {
			out = append(out, d.NS)
		}
	}
	return out, cur.Err()
}

func (s *store) Refs(ctx context.Context, fn func(string) error) error {
	var colls []string
	if s.cfg.PerNamespace {
		cur, err := s.db.Collection(s.shared.Meta).Find(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$regex", Value: "^ns:"}}}})
		if err != nil {
			return err
		}
		for cur.Next(ctx) {
			var d struct {
				NS string `bson:"ns"`
			}
			if cur.Decode(&d) == nil && d.NS != "" {
				l, err := naming.For("mongodb", s.cfg.Template, s.cfg.Prefix, d.NS, true)
				if err != nil {
					cur.Close(ctx)
					return err
				}
				colls = append(colls, l.Contexts)
			}
		}
		cur.Close(ctx)
	} else {
		colls = []string{s.shared.Contexts}
	}
	for _, name := range colls {
		cur, err := s.db.Collection(name).Find(ctx, bson.D{}, options.Find().SetProjection(bson.D{{Key: "bytes", Value: 1}, {Key: "map", Value: 1}}))
		if err != nil {
			return err
		}
		for cur.Next(ctx) {
			var d struct {
				Bytes int64  `bson:"bytes"`
				Map   string `bson:"map"`
			}
			if err := cur.Decode(&d); err != nil {
				cur.Close(ctx)
				return err
			}
			refs, err := chunkmap.FromText(d.Map, d.Bytes)
			if err != nil {
				cur.Close(ctx)
				return err
			}
			for _, c := range refs {
				if err := fn(c.Address); err != nil {
					cur.Close(ctx)
					return err
				}
			}
		}
		err = cur.Err()
		cur.Close(ctx)
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *store) RegisterNode(ctx context.Context, n model.Node) error {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	_, err := s.db.Collection(s.shared.Nodes).UpdateOne(ctx, bson.D{{Key: "_id", Value: n.ID}},
		bson.D{{Key: "$set", Value: bson.D{{Key: "url", Value: n.URL}, {Key: "updated_ms", Value: n.UpdatedMs}}}}, options.UpdateOne().SetUpsert(true))
	return err
}

func (s *store) Nodes(ctx context.Context) ([]model.Node, error) {
	ctx, cancel := backend.Timeout(ctx, s.cfg)
	defer cancel()
	cur, err := s.db.Collection(s.shared.Nodes).Find(ctx, bson.D{})
	if err != nil {
		return nil, err
	}
	defer cur.Close(ctx)
	var out []model.Node
	for cur.Next(ctx) {
		var d struct {
			ID      string `bson:"_id"`
			URL     string `bson:"url"`
			Updated int64  `bson:"updated_ms"`
		}
		if err := cur.Decode(&d); err != nil {
			return nil, err
		}
		out = append(out, model.Node{ID: d.ID, URL: d.URL, UpdatedMs: d.Updated})
	}
	return out, cur.Err()
}
