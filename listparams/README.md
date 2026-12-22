# listparams

Lee paginación, orden y filtros de la query de Fiber. No depende de los tipos del servicio: el handler traduce `Result`.

```go
var listSpec = listparams.Spec{
    AllowedFilters: []string{"status", "category_id"},
    AllowedSorts:   []string{"id", "created_at", "name"},
    DefaultSort:    "created_at DESC",
}

func (h *Handler) List(c fiber.Ctx) error {
    p := listparams.Parse(c, listSpec)
    items, total, err := h.uc.List(c.Context(), domain.ListOpts{
        Page: p.Page, Limit: p.Limit,
        OrderBy: p.Sort, Search: p.Search,
        Filters: p.Filters,
    })
    // ...
}
```

- `page` es 1 o más; `limit` va de 1 a 100 y vale 20 por defecto.
- `?sort=campo:asc|desc` se valida contra `AllowedSorts` y sale como SQL (`campo DIR`), seguro para `gorm.Order()`. Si no está permitido, usa `DefaultSort`, que es obligatorio.
- Los filtros fuera de `AllowedFilters` se descartan sin error.
- Convención para rangos: `min_<campo>`, `max_<campo>`, `date_from` y `date_to`. Los interpreta el repositorio.
