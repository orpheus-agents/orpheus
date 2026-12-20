package store

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/orpheus-agents/orpheus/internal/session"
	"github.com/orpheus-agents/orpheus/internal/store/db"
)

func (s *Store) BrokerRequests(ctx context.Context, sid, rid uuid.UUID, service *uuid.UUID, errorsOnly, ascending bool, limit int, cursor string) (session.Page[db.BrokerRequest], error) {
	var page session.Page[db.BrokerRequest]
	if limit < 1 || limit > 100 {
		return page, session.Problem(422, "validation_error", "Invalid page limit.")
	}
	if _, err := GetRun(ctx, s.Pool, sid, rid); err != nil {
		return page, err
	}
	scope := fmt.Sprintf("broker/%s/%s/%v/%t", sid, rid, service, errorsOnly)
	if ascending {
		scope += "/asc"
	}
	var cursorID int64
	if cursor != "" && (decodeCursor(cursor, scope, &cursorID) != nil || cursorID < 1) {
		return page, session.Problem(400, "invalid_cursor", "Invalid cursor.")
	}
	q := db.New(s.Pool)
	params := db.ListBrokerRequestsParams{
		RunID: rid, ServiceID: service, ErrorsOnly: errorsOnly, CursorID: cursorID, PageSize: int32(limit + 1),
	}
	var rows []db.BrokerRequest
	var err error
	if ascending {
		rows, err = q.ListBrokerRequestsAsc(ctx, db.ListBrokerRequestsAscParams(params))
	} else {
		rows, err = q.ListBrokerRequests(ctx, params)
	}
	if err != nil {
		return page, err
	}
	if len(rows) > limit {
		rows = rows[:limit]
		page.NextCursor = new(encodeCursor(scope, rows[limit-1].ID))
	}
	page.Items = rows
	return page, nil
}

func (s *Store) BrokerServiceCodes(ctx context.Context, requests []db.BrokerRequest) (map[uuid.UUID]string, error) {
	codes := make(map[uuid.UUID]string)
	ids := make([]uuid.UUID, 0, len(requests))
	for _, r := range requests {
		if code, ok := s.Deployment.ServiceCodeByID[r.ServiceID]; ok {
			codes[r.ServiceID] = code
		}
		ids = append(ids, r.ServiceID)
	}
	if len(ids) == 0 {
		return codes, nil
	}
	rows, err := db.New(s.Pool).ServiceCodes(ctx, ids)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		codes[r.ID] = r.Code
	}
	return codes, nil
}
