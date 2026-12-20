# Secret storage

Explicit session and run environment maps are stored as AES-256-GCM payloads
in `secrets`, referenced by `sessions.env_secret_id` and `runs.env_secret_id`.
An empty map creates neither a secret nor a reference. Values are immutable.
The encryption key is `ENV_ENCRYPTION_KEY`, required by both API and worker.
Direct service credentials and account keys use the same key. Broker
credentials use an independent `BROKER_ENCRYPTION_KEY` on the API and broker.
Back up both keys separately from the database. Each service authenticates
`orpheus-service-v1\0` followed by its UUID. A delivery change re-encrypts
retained values under the destination key. The service and secret change
in one transaction.

Session payloads authenticate the session UUID. Run payloads authenticate
`orpheus-run-env-v1\0`, the session UUID, and the run UUID. Moving a reference to
another owner's secret causes decryption to fail.

## Writes and reads

Session and run creation write the encrypted value and its reference in the
owner's transaction. Failed admission rolls back the secret as well. Readers
use only the referenced secret; a NULL reference means no explicit environment.
Missing or damaged referenced secrets fail closed. API replays report
`503 storage_unavailable`. Temporary database read errors are retried by the
worker and do not consume hook launch attempts. Missing or invalid encrypted
data fails the run or hook.

## Integrity checks

This query should return zero orphaned secrets.

```sql
SELECT count(*) AS orphan_secrets FROM secrets x
WHERE NOT EXISTS (SELECT 1 FROM sessions s WHERE s.env_secret_id = x.id)
  AND NOT EXISTS (SELECT 1 FROM runs r WHERE r.env_secret_id = x.id)
  AND NOT EXISTS (SELECT 1 FROM llm_accounts a WHERE a.api_key_secret_id = x.id)
  AND NOT EXISTS (SELECT 1 FROM services v WHERE v.secret_id = x.id);
```

This checks references, not ciphertext authentication or the encryption key.

## Upgrading an existing installation

For existing installations, follow the
[v0.9.0 upgrade instructions](https://github.com/orpheus-agents/orpheus/blob/v0.9.0/docs/secret-storage.md),
including their prerequisites and reconciliation checks. Every API and worker
must reach v0.9.0 before applying migration 28 (the cleanup migration).
It refuses missing references or mismatching legacy copies before deleting
either column. On fresh installations, `migrate up` applies the full chain.

The cleanup migration limits each lock wait to five seconds. Waiting for both
tables can take about ten seconds and temporarily block API and worker queries. If a long
transaction prevents the migration, both columns remain intact; resolve the
blocking transaction and retry before continuing the rollout.

## Rollback

For schemas at version 42 or later, follow the
[service catalog cutover and downgrade guide](services.md#upgrading).

### Migration 28 only

Rolling back the image to v0.9.0 requires no schema rollback. For v0.8.0,
stop writers and run `migrate down` once using the image that applied migration
28 before starting the older version. This restores both legacy columns and their values without
the encryption key. Earlier versions require a separate offline rollback plan.

### Migration 35

Migration 35 converts existing service snapshots to codes and removes the
references contributed by those snapshots from explicit `env_from`. A manual
reference that duplicated a service reference is treated as service-provided.
Stop writers and back up the database before upgrading. Restoring the historical
snapshots for an earlier image requires that backup.
