package listparams

import (
	"slices"
	"strings"

	"github.com/gofiber/fiber/v3"
)

const (
	defaultLimit = 20
	maxLimit     = 100
)

type Spec struct {
	AllowedFilters []string

	AllowedSorts []string

	DefaultSort string
}

type Result struct {
	Page    int
	Limit   int
	Sort    string
	Search  string
	Filters map[string]any
}

func Parse(c fiber.Ctx, spec Spec) Result {
	page := fiber.Query[int](c, "page", 1)
	limit := fiber.Query[int](c, "limit", defaultLimit)
	page, limit = ClampPage(page, limit)

	r := Result{
		Page:    page,
		Limit:   limit,
		Sort:    ResolveSort(c, spec.AllowedSorts, spec.DefaultSort),
		Search:  strings.TrimSpace(c.Query("q")),
		Filters: map[string]any{},
	}
	for _, k := range spec.AllowedFilters {
		if v := strings.TrimSpace(c.Query(k)); v != "" {
			r.Filters[k] = v
		}
	}
	return r
}

func ResolveSort(c fiber.Ctx, allowed []string, defaultSort string) string {
	raw := strings.TrimSpace(c.Query("sort"))
	if raw == "" {
		return defaultSort
	}
	parts := strings.SplitN(raw, ":", 2)
	field := strings.ToLower(strings.TrimSpace(parts[0]))
	dir := "ASC"
	if len(parts) == 2 && strings.EqualFold(strings.TrimSpace(parts[1]), "desc") {
		dir = "DESC"
	}
	if !slices.Contains(allowed, field) {
		return defaultSort
	}
	return field + " " + dir
}

func ClampPage(page, limit int) (int, int) {
	if page < 1 {
		page = 1
	}
	if limit < 1 {
		limit = defaultLimit
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	return page, limit
}
