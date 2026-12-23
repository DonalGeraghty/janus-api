package main

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type object = map[string]any

type database struct {
	firestore *firestore.Client
	mu        sync.Mutex
	memory    map[string]object
}

type transaction struct {
	db     *database
	remote *firestore.Transaction
	writes map[string]object
}

type document struct {
	id   string
	data object
}

type filter struct {
	field string
	op    string
	value any
}

func (db *database) run(ctx context.Context, action func(*transaction) error) error {
	if db.firestore != nil {
		return db.firestore.RunTransaction(ctx, func(_ context.Context, remote *firestore.Transaction) error {
			tx := &transaction{db: db, remote: remote, writes: make(map[string]object)}
			if err := action(tx); err != nil {
				return err
			}
			for path, data := range tx.writes {
				ref := db.firestore.Doc(path)
				var err error
				if data == nil {
					err = remote.Delete(ref)
				} else {
					err = remote.Set(ref, data)
				}
				if err != nil {
					return err
				}
			}
			return nil
		})
	}

	db.mu.Lock()
	defer db.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	tx := &transaction{db: db, writes: make(map[string]object)}
	if err := action(tx); err != nil {
		return err
	}
	if db.memory == nil {
		db.memory = make(map[string]object)
	}
	for path, data := range tx.writes {
		if data == nil {
			delete(db.memory, path)
		} else {
			db.memory[path] = clone(data)
		}
	}
	return nil
}

func (tx *transaction) get(path string) (object, error) {
	if data, ok := tx.writes[path]; ok {
		return clone(data), nil
	}
	if tx.remote == nil {
		return clone(tx.db.memory[path]), nil
	}
	snapshot, err := tx.remote.Get(tx.db.firestore.Doc(path))
	if status.Code(err) == codes.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return snapshot.Data(), nil
}

func (tx *transaction) set(path string, data object) {
	tx.writes[path] = clone(data)
}

func (tx *transaction) remove(path string) {
	tx.writes[path] = nil
}

func (tx *transaction) list(path string, limit int, filters ...filter) ([]document, error) {
	return tx.query(path, limit, "", filters...)
}

func (tx *transaction) query(path string, limit int, descending string, filters ...filter) ([]document, error) {
	documents := []document{}
	if tx.remote == nil {
		prefix := path + "/"
		for _, key := range slices.Sorted(maps.Keys(tx.db.memory)) {
			id, ok := strings.CutPrefix(key, prefix)
			if !ok || strings.Contains(id, "/") {
				continue
			}
			data := tx.db.memory[key]
			matches := true
			for _, condition := range filters {
				if !matchesFilter(data[condition.field], condition) {
					matches = false
					break
				}
			}
			if matches {
				documents = append(documents, document{id, clone(data)})
				if descending == "" && limit > 0 && len(documents) == limit {
					break
				}
			}
		}
		if descending != "" {
			slices.SortStableFunc(documents, func(left, right document) int {
				a, _ := left.data[descending].(time.Time)
				b, _ := right.data[descending].(time.Time)
				return b.Compare(a)
			})
			if limit > 0 && len(documents) > limit {
				documents = documents[:limit]
			}
		}
		return documents, nil
	}
	query := tx.db.firestore.Collection(path).Query
	for _, condition := range filters {
		query = query.Where(condition.field, condition.op, condition.value)
	}
	if descending != "" {
		query = query.OrderBy(descending, firestore.Desc)
	}
	if limit > 0 {
		query = query.Limit(limit)
	}
	results := tx.remote.Documents(query)
	defer results.Stop()
	for {
		item, err := results.Next()
		if errors.Is(err, iterator.Done) {
			return documents, nil
		}
		if err != nil {
			return nil, err
		}
		documents = append(documents, document{item.Ref.ID, item.Data()})
	}
}

func matchesFilter(value any, condition filter) bool {
	if condition.op == "==" {
		return value == condition.value
	}
	var comparison int
	switch left := value.(type) {
	case string:
		comparison = strings.Compare(left, str(condition.value))
	case time.Time:
		right, ok := condition.value.(time.Time)
		if !ok {
			return false
		}
		comparison = left.Compare(right)
	default:
		return false
	}
	switch condition.op {
	case ">=":
		return comparison >= 0
	case "<=":
		return comparison <= 0
	case "<":
		return comparison < 0
	}
	return false
}

func clone(data object) object {
	if data == nil {
		return nil
	}
	result := make(object, len(data))
	for key, value := range data {
		result[key] = cloneValue(value)
	}
	return result
}

func cloneValue(value any) any {
	switch typed := value.(type) {
	case object:
		return clone(typed)
	case []any:
		result := make([]any, len(typed))
		for i, item := range typed {
			result[i] = cloneValue(item)
		}
		return result
	case []object:
		result := make([]object, len(typed))
		for i, item := range typed {
			result[i] = clone(item)
		}
		return result
	default:
		return value
	}
}
