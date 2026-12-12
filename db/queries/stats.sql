-- name: GetStats :one
-- SUM over no rows is NULL, so a server with no blobs needs the COALESCE.
-- CAST(... AS BIGINT) keeps the generated field an int64 on Postgres, where
-- SUM(BIGINT) is NUMERIC (see SumMirroredMediaSize). The COUNTs are never NULL.
SELECT CAST(COALESCE(SUM(size), 0) AS BIGINT) AS bytes_stored,
       COUNT(*) AS blob_count,
       COUNT(DISTINCT(pubkey)) AS pubkey_count
FROM blobs;
