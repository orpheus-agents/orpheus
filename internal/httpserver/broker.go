package httpserver

import (
	"context"
	"strconv"

	"github.com/orpheus-agents/orpheus/internal/api"
)

func (s *Server) ListBrokerRequests(ctx context.Context, r api.ListBrokerRequestsRequestObject) (api.ListBrokerRequestsResponseObject, error) {
	p := r.Params
	ascending := value(p.Order, api.ListBrokerRequestsParamsOrderDesc) == api.ListBrokerRequestsParamsOrderAsc
	page, err := s.Store.BrokerRequests(ctx, r.Sid, r.Rid, p.ServiceID, value(p.ErrorsOnly, false), ascending, value(p.Limit, 50), value(p.Cursor, ""))
	if err != nil {
		return nil, err
	}
	codes, err := s.Store.BrokerServiceCodes(ctx, page.Items)
	if err != nil {
		return nil, err
	}
	out := api.ListBrokerRequests200JSONResponse{Items: make([]api.BrokerRequest, 0, len(page.Items)), NextCursor: page.NextCursor}
	for _, row := range page.Items {
		item := api.BrokerRequest{ID: strconv.FormatInt(row.ID, 10), StartedAt: row.StartedAt, DurationMs: row.DurationMs, ServiceID: row.ServiceID, Method: row.Method, RequestTarget: row.RequestTarget, Phase: row.Phase, Outcome: api.BrokerRequestOutcome(row.Outcome)}
		if code, ok := codes[row.ServiceID]; ok {
			item.ServiceCode = &code
		}
		if row.HttpStatus != nil {
			item.HTTPStatus = new(int(*row.HttpStatus))
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}
