-- +goose Up
-- The LMS workflow scopes subscriptions, seats and approvals to core's
-- facilities, so the provider role reads them as well as users (00001).
GRANT SELECT ON public.facilities TO provider;

-- +goose Down
REVOKE SELECT ON public.facilities FROM provider;
