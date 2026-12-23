package httpserver

import (
	"context"

	"github.com/orpheus-agents/orpheus/internal/api"
)

func (s *Server) GetServices(ctx context.Context, r api.GetServicesRequestObject) (api.GetServicesResponseObject, error) {
	p := r.Params
	page, err := s.Store.Services(ctx, value(p.Code, nil), p.Search, value(p.Limit, 50), value(p.Cursor, ""))
	if err != nil {
		return nil, err
	}
	items := make([]api.Service, 0, len(page.Items))
	for _, v := range page.Items {
		item := api.Service{ID: v.ID, Code: v.Code, Name: v.Name, Description: v.Description, Delivery: api.ServiceDelivery(v.Delivery), EnvNames: v.EnvNames()}
		if v.Broker != nil {
			item.Broker = &api.ServiceBroker{Auth: api.ServiceBrokerAuth(v.Broker.Auth), Header: v.Broker.Header}
		}
		items = append(items, item)
	}
	return api.GetServices200JSONResponse{Items: items, NextCursor: page.NextCursor, PrevCursor: page.PrevCursor}, nil
}

func (s *Server) GetService(ctx context.Context, r api.GetServiceRequestObject) (api.GetServiceResponseObject, error) {
	v, err := s.Store.Service(ctx, r.ID)
	if err != nil {
		return nil, err
	}
	return mapResponse[api.GetService200JSONResponse](v)
}

func (s *Server) CreateService(ctx context.Context, r api.CreateServiceRequestObject) (api.CreateServiceResponseObject, error) {
	v, err := s.Store.SaveService(ctx, nil, *r.Body)
	if err != nil {
		return nil, err
	}
	return mapResponse[api.CreateService201JSONResponse](v)
}

func (s *Server) UpdateService(ctx context.Context, r api.UpdateServiceRequestObject) (api.UpdateServiceResponseObject, error) {
	v, err := s.Store.SaveService(ctx, &r.ID, *r.Body)
	if err != nil {
		return nil, err
	}
	return mapResponse[api.UpdateService200JSONResponse](v)
}

func (s *Server) DeleteService(ctx context.Context, r api.DeleteServiceRequestObject) (api.DeleteServiceResponseObject, error) {
	if err := s.Store.DeleteService(ctx, r.ID); err != nil {
		return nil, err
	}
	return api.DeleteService204Response{}, nil
}
