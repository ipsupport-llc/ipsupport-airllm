-- context_window is the context window, in tokens, an alias publishes in
-- GET /v1/models (as context_length) so a client can fit a long task to it.
-- 0 means unset: the gateway asks the alias's targets' upstreams and
-- publishes the smallest window they report.
ALTER TABLE model_aliases
    ADD COLUMN context_window int NOT NULL DEFAULT 0 CHECK (context_window >= 0);
