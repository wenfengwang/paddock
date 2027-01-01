-- SPDX-License-Identifier: AGPL-3.0-only

ALTER TABLE api_template_versions RENAME COLUMN document TO secrets;
UPDATE api_template_versions SET secrets = coalesce(secrets->'secrets', '[]');
