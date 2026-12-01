-- The API token that made each tool-policy change, as the tool-call audit
-- records it (#21).
ALTER TABLE tool_policy_changes ADD COLUMN token_id text;
