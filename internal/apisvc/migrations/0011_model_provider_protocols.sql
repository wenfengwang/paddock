-- SPDX-License-Identifier: AGPL-3.0-only

DELETE FROM api_things WHERE kind = 'model provider' AND doc->>'kind' = 'gemini';
UPDATE api_things SET doc = doc - 'kind' || jsonb_build_object('protocols', jsonb_build_array(doc->'kind'))
WHERE kind = 'model provider';
