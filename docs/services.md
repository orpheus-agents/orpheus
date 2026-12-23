# Service settings

Create a service in **Settings → Services** or with `POST /api/v1/services`.
Use a stable code in workflows. The API assigns a UUID and never returns
secret values. Only trusted operators should have write access. An editor
can redirect a saved credential or deliver it directly to the sandbox.
Service settings use the same access rules as profiles and accounts. In
`anonymous` mode anyone with access can edit services. Use that mode only
in isolated, trusted environments. Origin and CSRF checks do not identify
the operator.

```json
{
  "code": "helpdesk",
  "name": "Helpdesk",
  "description": "Read support tickets.",
  "delivery": "direct",
  "endpoint": "https://helpdesk.example.com/api",
  "environment": {
    "HELPDESK_URL": {"from": "endpoint"},
    "HELPDESK_HOST": {"from": "endpoint.host"},
    "REGION": "eu"
  },
  "credentials": {"token": "HELPDESK_TOKEN"},
  "secrets": {"token": "example-only"}
}
```

Assign each client variable only once within a service.
Use literals only for public settings. The client receives the URL including
its path, the host including any port, and the secret as `HELPDESK_TOKEN`.
With [broker delivery](service-broker.md), the client receives the broker
origin and a signed token. Header and Bearer use one credential. Basic uses
`username` and `password`. Basic rejects ASCII control characters in both fields
and colons in usernames. Header values
must be valid HTTP field values without surrounding whitespace. Bearer
tokens must follow RFC 6750 section 2.1. These checks also apply when you
reuse a saved secret with another authentication method.

List records with `GET /api/v1/services`. Use `GET`, `PATCH` or `DELETE` on
`/api/v1/services/{id}`. Rotate one field with
`{"secrets":{"token":"new-example-only"}}`. The broker reads the new value
on its next request. Direct processes retain their environment until restart.

A PATCH replaces each supplied map except `secrets`. Saved secrets follow
field names across endpoint, delivery and client variable changes. Supply a
value for each new field. Removing a field deletes its secret. To switch
to direct delivery, send `{"delivery":"direct","broker":null}`.

## List services

GET /api/v1/services returns up to 50 services by default in code order.
Set `limit` from 1 to 200. Pass either non-null `next_cursor` or `prev_cursor` as `cursor`
with the same filters. Restart from the first page when filters change.

Use `?search=help` for a literal, case-insensitive substring in the code,
name or description. Include at least one non-whitespace character.
Use UTF-8 for both the PostgreSQL database and client connection for Unicode
simple case folding. For example, `Straße` matches `STRAẞE` but not `STRASSE`.
With other encodings, use ASCII search terms. Other terms return 422.
Alternatively, use `?code=gitlab&code=helpdesk`
to look up up to 50 distinct exact codes. Missing codes are omitted.

## Selections

Pass code strings in `configuration.sandbox.services` for the agent and
session hooks. Top-level `services` add credentials only for the run's
`before_run` and `after_run` hooks. Run assignments override session values.
Conflicting values at the same level fail process preparation.

Session and run responses return `{code, id}` objects. The ID records the
service selected at admission. Selections made before the catalog existed
and references to deleted services have a null ID. Events retain their original snapshots.
The worker resolves each code again when preparing a process.

## Upgrading

The API and worker accept only `credential_stores` in the runtime TOML.
The broker no longer reads a configuration file.

For broker delivery, configure the same `BROKER_ENCRYPTION_KEY` on the API
and broker before saving services. Keep the existing key if present. If
neither process has one, follow [broker setup](service-broker.md#setup).

If your current API supports service settings, create missing services in
Web or through the API before upgrading. For older databases, follow the
[migration sequence below](#databases-before-migration-43). There is no
automatic import.

Keep the codes used by workflows, hooks, Space tasks and queued runs.
Preserve each client variable name, including any former `as` override.
Enter the credential values from the previous environment. Remove
`[services.*]` sections before starting the new API and worker.

Check explicit `env_from` references separately. Each name must be in
`HARNESS_ENV_ALLOWLIST` and present on the worker. Service credentials grant
no access to worker variables. Remove unused credentials from the environment.

A new record has a different UUID. Tokens from an older definition return
403. Start a new session if necessary. Deleting a record revokes its tokens.
Recreating the same code does not restore them or relink historical selections.

### Databases before migration 43

Plan downtime for the schema change. Migration 43 breaks both reads and
writes by older versions. Migration 44 moves selections and converts events.

1. Pause incoming work. Stop the old API, worker and broker. Back up the
   database and preserve a separate copy of the old configuration.
2. Run `migrate up` through migration 45. If a step fails, keep processes
   stopped, correct the cause and repeat `migrate up`.
3. Start only the updated API with the credential store TOML and the keys
   described above. Keep admission closed to clients.
4. Create the required services through the API. Migration 44 preserves
   selection codes but leaves the catalog empty. Before workers pick up
   queued runs, check groups of up to 50 distinct codes using
   `GET /api/v1/services?code=gitlab&code=grafana&limit=50`. Compare the
   codes in `items` with each requested group. Create any missing services.
5. Start the broker if used, then the workers. Resume incoming work.

To downgrade, stop all three processes. With an empty catalog, run
`migrate down` once per version through 42 until version 41 is current.
Then start the previous versions and their clients. A populated catalog
blocks downgrade. Restoring a pre-upgrade backup loses subsequent writes.
