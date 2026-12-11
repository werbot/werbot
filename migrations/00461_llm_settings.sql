-- +goose Up
-- An organization's LLM endpoint for command explanations. The API key is
-- sealed by secretbox and never returned; an explanation is stored once per
-- approval.
ALTER TABLE org_setting
    ADD llm_base_url text NOT NULL DEFAULT '' CHECK (length(llm_base_url) <= 2048),
    ADD llm_model text NOT NULL DEFAULT '' CHECK (length(llm_model) <= 128),
    ADD llm_api_key_ciphertext bytea NULL,
    ADD llm_key_id text NULL,
    ADD CONSTRAINT org_setting_llm_key CHECK ((llm_api_key_ciphertext IS NULL) = (llm_key_id IS NULL));
ALTER TABLE approval ADD explanation text NULL;

-- +goose Down
ALTER TABLE approval DROP COLUMN explanation;
ALTER TABLE org_setting
    DROP CONSTRAINT org_setting_llm_key,
    DROP COLUMN llm_key_id,
    DROP COLUMN llm_api_key_ciphertext,
    DROP COLUMN llm_model,
    DROP COLUMN llm_base_url;
