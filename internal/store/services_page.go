package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/orpheus-agents/orpheus/internal/config"
	"github.com/orpheus-agents/orpheus/internal/session"
	"github.com/orpheus-agents/orpheus/internal/store/db"
	"github.com/orpheus-agents/orpheus/internal/templates"
)

type ServicePage struct {
	Items                  []config.Service
	NextCursor, PrevCursor *string
}

type servicePosition struct {
	Code      string
	Direction string
	Inclusive bool
}

// serviceSearch builds a translate() table for just the case variants that
// can match the literal term. Use the same Unicode simple fold on every
// database, including PostgreSQL installations with LC_CTYPE=C and no ICU.
func serviceSearch(term string, unicodeSearch bool) (folded, variants, replacements string) {
	var from, to strings.Builder
	seen := make(map[rune]rune)
	folded = strings.Map(func(r rune) rune {
		if canonical, ok := seen[r]; ok {
			return canonical
		}
		seen[r] = r
		for other := unicode.SimpleFold(r); other != r; other = unicode.SimpleFold(other) {
			// Even an ASCII search for "key" would otherwise send the
			// Kelvin sign to databases that cannot represent it.
			if !unicodeSearch && other > unicode.MaxASCII {
				continue
			}
			seen[other] = r
			from.WriteRune(other)
			to.WriteRune(r)
		}
		return r
	}, term)
	return folded, from.String(), to.String()
}

func (s *Store) Services(ctx context.Context, codes []string, search *string, limit int, cursor string) (ServicePage, error) {
	var page ServicePage
	if err := validLimit(limit); err != nil {
		return page, err
	}
	var term string
	if search != nil {
		if len(codes) > 0 || strings.TrimSpace(*search) == "" || strings.ContainsRune(*search, 0) || !utf8.ValidString(*search) {
			return page, templates.Invalid("query", "search", "invalid_value", "Provide nonempty search text without code filters.")
		}
		term = *search
	}
	codes = slices.Sorted(slices.Values(codes))
	raw, _ := json.Marshal(codes)
	scope := fmt.Sprintf("services:%x", sha256.Sum256(append(raw, term...)))
	var pos servicePosition
	if cursor != "" && (decodeCursor(cursor, scope, &pos) != nil || !config.ValidServiceCode(pos.Code) || (pos.Direction != "prev" && pos.Direction != "next")) {
		err := session.Problem(422, "invalid_cursor", "Invalid service page cursor.")
		err.Problem.Details = []session.Detail{{Path: []any{"query", "cursor"}, Code: "invalid_value"}}
		return page, err
	}
	err := s.Snapshot(ctx, func(tx pgx.Tx) error {
		conn := tx.Conn().PgConn()
		unicodeSearch := conn.ParameterStatus("server_encoding") == "UTF8" && conn.ParameterStatus("client_encoding") == "UTF8"
		if !unicodeSearch && utf8.RuneCountInString(term) != len(term) {
			return templates.Invalid("query", "search", "invalid_value", "Non-ASCII service search requires UTF-8.")
		}
		folded, variants, replacements := serviceSearch(term, unicodeSearch)
		q := db.New(tx)
		backward := pos.Direction == "prev"
		rows, err := q.ListServices(ctx, db.ListServicesParams{Codes: codes, Search: folded, Variants: variants, Replacements: replacements, Backward: backward, Anchor: pos.Code, Inclusive: pos.Inclusive, PageLimit: int32(limit)})
		if err != nil {
			return err
		}
		if backward {
			slices.Reverse(rows)
		}
		for _, row := range rows {
			v, err := ServiceSettings(row)
			if err != nil {
				return err
			}
			page.Items = append(page.Items, v)
		}
		if len(rows) == 0 && cursor == "" {
			return nil
		}
		for _, dir := range []string{"prev", "next"} {
			// If the whole page disappeared, include the old anchor on the way back.
			boundary := servicePosition{Code: pos.Code, Direction: dir, Inclusive: dir != pos.Direction}
			if len(rows) > 0 {
				boundary.Inclusive = false
				boundary.Code = rows[0].Code
				if dir == "next" {
					boundary.Code = rows[len(rows)-1].Code
				}
			}
			exists, err := q.ServicePageBoundary(ctx, db.ServicePageBoundaryParams{Codes: codes, Search: folded, Variants: variants, Replacements: replacements, Anchor: boundary.Code, Backward: dir == "prev", Inclusive: boundary.Inclusive})
			if err != nil {
				return err
			}
			if exists {
				token := encodeCursor(scope, boundary)
				if dir == "prev" {
					page.PrevCursor = &token
				} else {
					page.NextCursor = &token
				}
			}
		}
		return nil
	})
	return page, err
}
