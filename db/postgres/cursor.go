package postgres

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"gorm.io/gorm"
)

const (
	defaultCursorLimit = 20
	maxCursorLimit     = 100
	cursorSeparator    = "|"
)

var ErrInvalidCursor = errors.New("invalid cursor")

type CursorKind int

const (
	CursorInt CursorKind = iota
	CursorTime
	CursorText
	CursorUUID
)

type CursorSort struct {
	Column   string
	Kind     CursorKind
	IDColumn string
	IDKind   CursorKind
	Desc     bool
}

type CursorKey struct {
	value string
	id    string
}

func IntKey[ID int64 | string](value int64, id ID) CursorKey {
	return CursorKey{value: strconv.FormatInt(value, 10), id: fmt.Sprint(id)}
}

func TimeKey[ID int64 | string](value time.Time, id ID) CursorKey {
	return CursorKey{value: value.UTC().Format(time.RFC3339Nano), id: fmt.Sprint(id)}
}

func TextKey[ID int64 | string](value string, id ID) CursorKey {
	return CursorKey{value: value, id: fmt.Sprint(id)}
}

type CursorPage[T any] struct {
	Items      []T     `json:"items"`
	Limit      int     `json:"limit"`
	NextCursor *string `json:"next_cursor"`
	HasMore    bool    `json:"has_more"`
}

func MapCursorPage[T, R any](page CursorPage[T], convert func([]T) []R) CursorPage[R] {
	items := convert(page.Items)
	if items == nil {
		items = []R{}
	}
	return CursorPage[R]{Items: items, Limit: page.Limit, NextCursor: page.NextCursor, HasMore: page.HasMore}
}

func PaginateCursor[T any](
	tx *gorm.DB, sort CursorSort, cursor string, limit int, keyOf func(T) CursorKey,
) (CursorPage[T], error) {
	if limit < 1 {
		limit = defaultCursorLimit
	}
	limit = min(limit, maxCursorLimit)
	page := CursorPage[T]{Items: []T{}, Limit: limit}

	direction, comparison := "ASC", ">"
	if sort.Desc {
		direction, comparison = "DESC", "<"
	}
	if cursor != "" {
		value, id, err := decodeCursor(cursor, sort)
		if err != nil {
			return page, err
		}
		tx = tx.Where(fmt.Sprintf("(%s, %s) %s (?, ?)", sort.Column, sort.IDColumn, comparison), value, id)
	}

	var rows []T
	order := fmt.Sprintf("%s %s, %s %s", sort.Column, direction, sort.IDColumn, direction)
	if err := tx.Order(order).Limit(limit + 1).Find(&rows).Error; err != nil {
		return page, fmt.Errorf("paginate with cursor: %w", err)
	}
	if len(rows) > limit {
		rows = rows[:limit]
		next := encodeCursor(keyOf(rows[limit-1]))
		page.HasMore, page.NextCursor = true, &next
	}
	if len(rows) > 0 {
		page.Items = rows
	}
	return page, nil
}

func encodeCursor(key CursorKey) string {
	return base64.RawURLEncoding.EncodeToString([]byte(key.value + cursorSeparator + key.id))
}

func decodeCursor(cursor string, sort CursorSort) (value, id any, err error) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return nil, nil, ErrInvalidCursor
	}
	cut := strings.LastIndex(string(raw), cursorSeparator)
	if cut < 0 {
		return nil, nil, ErrInvalidCursor
	}
	value, valueErr := parseCursorPart(string(raw[:cut]), sort.Kind)
	id, idErr := parseCursorPart(string(raw[cut+1:]), sort.IDKind)
	if valueErr != nil || idErr != nil {
		return nil, nil, ErrInvalidCursor
	}
	return value, id, nil
}

func parseCursorPart(part string, kind CursorKind) (any, error) {
	switch kind {
	case CursorInt:
		return strconv.ParseInt(part, 10, 64)
	case CursorTime:
		return time.Parse(time.RFC3339Nano, part)
	case CursorText:
		if !validCursorText(part) {
			return nil, ErrInvalidCursor
		}
		return part, nil
	case CursorUUID:
		if !isUUID(part) {
			return nil, ErrInvalidCursor
		}
		return part, nil
	default:
		return nil, ErrInvalidCursor
	}
}

func validCursorText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func isUUID(s string) bool {
	digits := strings.ReplaceAll(s, "-", "")
	if len(digits) != 32 || (len(s) != 32 && len(s) != 36) {
		return false
	}
	_, err := hex.DecodeString(digits)
	return err == nil
}
