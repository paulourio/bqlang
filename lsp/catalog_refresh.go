package lsp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/paulourio/bqlang/catalog"
)

// refreshTableArgs is the object form of the bqpls.refreshTable argument.
// Table holds a reference as written in SQL; the projectId, datasetId and
// tableId fields name it by parts instead. URI, when set, limits the refresh
// to the catalog of that open document.
type refreshTableArgs struct {
	Table   string `json:"table"`
	Project string `json:"projectId"`
	Dataset string `json:"datasetId"`
	TableID string `json:"tableId"`
	URI     string `json:"uri"`
}

func parseRefreshTableArgs(args []json.RawMessage) (catalog.TableRef, string, *ResponseError) {
	invalid := &ResponseError{
		Code:    ErrCodeInvalidParams,
		Message: CommandRefreshTable + ` expects a table reference argument: "project.dataset.table" or {"table": ..., "uri": ...}`,
	}
	if len(args) == 0 {
		return catalog.TableRef{}, "", invalid
	}

	var a refreshTableArgs
	var s string
	switch {
	case json.Unmarshal(args[0], &s) == nil:
		a.Table = s
	case json.Unmarshal(args[0], &a) == nil:
	default:
		return catalog.TableRef{}, "", invalid
	}

	if a.Table == "" {
		if a.TableID == "" {
			return catalog.TableRef{}, "", invalid
		}

		return catalog.TableRef{Project: a.Project, Dataset: a.Dataset, Table: a.TableID}, a.URI, nil
	}

	ref, err := catalog.ParseTableRef(a.Table)
	if err != nil {
		return catalog.TableRef{}, "", &ResponseError{Code: ErrCodeInvalidParams, Message: err.Error()}
	}

	return ref, a.URI, nil
}

// executeRefreshTable runs bqpls.refreshTable: it refreshes one table in the
// catalog of the named document, or in every catalog the server holds.
func (s *Server) executeRefreshTable(ctx context.Context, args []json.RawMessage) (any, *ResponseError) {
	ref, uri, rpcErr := parseRefreshTableArgs(args)
	if rpcErr != nil {
		return nil, rpcErr
	}

	stores, rpcErr := s.refreshTargetStores(uri)
	if rpcErr != nil {
		return nil, rpcErr
	}

	var (
		total    catalog.RefreshStats
		resolved int
		firstErr error
	)
	for _, st := range stores {
		stats, err := st.RefreshTable(ref)
		switch {
		case err == nil:
			total = total.Add(stats)
			resolved++
		case errors.Is(err, catalog.ErrInvalidTableRef):
		case firstErr == nil:
			firstErr = err
		}
	}

	// Re-analyze open documents now, republish their diagnostics, and
	// refresh semantic tokens and code lenses. Each refetch that completes
	// later repeats this through the store subscription.
	if resolved > 0 {
		s.resetCatalogSearchReuse()
		s.onCatalogUpdate(ref)
	}

	switch {
	case firstErr != nil:
		s.logger.WarnContext(ctx, "catalog table refresh incomplete", slog.String("table", ref.FullName()), slog.Any("error", firstErr))

		return nil, &ResponseError{Code: ErrCodeInternalError, Message: firstErr.Error()}
	case resolved == 0:
		return nil, &ResponseError{
			Code:    ErrCodeInvalidParams,
			Message: "table reference " + ref.FullName() + " needs a project and dataset: no default_project or default_dataset applies",
		}
	default:
		return total, nil
	}
}

// executeRefreshCatalog runs bqpls.refreshCatalog: it marks every cached
// table of the named document's catalog, or of every catalog the server
// holds, for a refetch on its next lookup.
func (s *Server) executeRefreshCatalog(args []json.RawMessage) (any, *ResponseError) {
	uri, _ := commandStringArg(args, "uri")

	stores, rpcErr := s.refreshTargetStores(uri)
	if rpcErr != nil {
		return nil, rpcErr
	}

	var total catalog.RefreshStats
	for _, st := range stores {
		total = total.Add(st.RefreshAll())
	}

	s.resetCatalogSearchReuse()
	s.onCatalogUpdate(catalog.TableRef{})

	return total, nil
}

// refreshTargetStores returns the catalog of the open document uri, or every
// distinct catalog the server holds when uri is empty.
func (s *Server) refreshTargetStores(uri string) ([]*catalog.Store, *ResponseError) {
	if uri != "" {
		s.docsMu.RLock()
		doc, open := s.docs[uri]
		var st *catalog.Store
		if open {
			st = doc.store
		}
		s.docsMu.RUnlock()

		if !open {
			return nil, &ResponseError{Code: ErrCodeInvalidParams, Message: "document not open: " + uri}
		}

		if st == nil {
			st = s.defaultStore
		}

		return []*catalog.Store{st}, nil
	}

	seen := make(map[*catalog.Store]struct{})
	var out []*catalog.Store
	add := func(st *catalog.Store) {
		if st == nil {
			return
		}

		if _, dup := seen[st]; !dup {
			seen[st] = struct{}{}
			out = append(out, st)
		}
	}

	add(s.defaultStore)

	s.storesMu.Lock()
	for _, st := range s.stores {
		add(st)
	}
	s.storesMu.Unlock()

	return out, nil
}
