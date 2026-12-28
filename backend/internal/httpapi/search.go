package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yuxincs/loom/backend/internal/jsonutil"
	"github.com/yuxincs/loom/backend/internal/search"
	"github.com/yuxincs/loom/backend/internal/textutil"
)

func (s *server) list(w http.ResponseWriter, r *http.Request) error {
	var f search.Filters
	params, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return bad("Invalid document filters")
	}
	for k, values := range params {
		if len(values) != 1 {
			return bad("Invalid document filters")
		}
		value := values[0]
		switch k {
		case "collection":
			id, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				return bad("Invalid document filters")
			}
			f.Collection = &id
		case "duplicates":
			if value != "true" && value != "false" {
				return bad("Invalid document filters")
			}
			f.Duplicates = value == "true"
		case "ids":
			f.IDs = &value
		case "sort":
			f.Sort = value
		case "offset", "limit":
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 {
				return bad("Invalid document filters")
			}
			if k == "limit" {
				f.Limit = &n
			} else {
				f.Offset = n
			}
		default:
			return bad("Invalid document filters")
		}
	}
	return s.page(w, r.Context(), f, "", false)
}

func (s *server) search(w http.ResponseWriter, r *http.Request) error {
	invalid := bad("Invalid search parameters")
	if r.URL.ForceQuery || r.URL.RawQuery != "" {
		return invalid
	}
	var body jsonutil.Fields
	if err := decodeJSON(r, &body, false); err != nil {
		return invalid
	}
	var q string
	var semantic bool
	var f search.Filters
	targets := map[string]any{
		"q": &q, "semantic": &semantic, "collection": &f.Collection, "duplicates": &f.Duplicates,
		"ids": &f.IDs, "sort": &f.Sort, "offset": &f.Offset, "limit": &f.Limit,
	}
	for key, raw := range body {
		if string(raw) == "null" && key != "collection" && key != "ids" && key != "limit" {
			return invalid
		}
		target, ok := targets[key]
		if !ok || json.Unmarshal(raw, target) != nil {
			return invalid
		}
	}
	term := textutil.Lower(strings.TrimSpace(q))
	if term == "" || utf8.RuneCountInString(q) > 256 || utf8.RuneCountInString(term) > 256 {
		return invalid
	}
	return s.page(w, r.Context(), f, term, semantic)
}

func (s *server) page(w http.ResponseWriter, ctx context.Context, f search.Filters, term string, semantic bool) error {
	result, err := s.lib.Documents.Page(ctx, f, term, semantic)
	if err != nil {
		return err
	}
	return writeJSON(w, http.StatusOK, result)
}
