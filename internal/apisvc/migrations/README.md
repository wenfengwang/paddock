# API service migrations

The API service's SQL migrations, named `NNNN_slug.sql` and applied in order when the service starts; see `internal/platform/migrate`. The runner does not re-apply a file it has already applied, and production databases are kept across releases, so a schema change is a new file with the next number; an applied file is never edited.
