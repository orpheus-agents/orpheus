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

## Selections

Pass code strings in `configuration.sandbox.services` for the agent and
session hooks. Top-level `services` add credentials only for the run's
`before_run` and `after_run` hooks. Run assignments override session values.
Conflicting values at the same level fail process preparation.

Session and run responses return `{code, id}` objects. The ID records the
database selection at admission. Older selections, file definitions and
deleted services have a null ID. Events retain their original snapshots.
The worker resolves each code again when preparing a process.

## Upgrading

Before upgrading, check credential field names in TOML. Rename any
whitespace-only field to a nonblank role such as `key`. Preserve its
environment assignment. Invalid definitions prevent startup.

Plan downtime for the schema change. Migration 43 breaks both reads and
writes by older versions. Migration 44 moves selections and converts events.

1. Stop the old API, worker and broker. Back up the database.
2. Run `migrate up` through migration 45. If a step fails, keep processes
   stopped, correct the cause and repeat `migrate up`.
3. Start the updated processes and clients after all migrations succeed.

To downgrade, stop all three processes. With an empty catalog, run
`migrate down` once per version through 42 until version 41 is current.
Then start the previous versions and their clients. A populated catalog
blocks downgrade. Restoring a pre-upgrade backup loses subsequent writes.

The catalog starts empty. File definitions still work for execution but
are absent from the list. Create each service manually with the same code.
A database record replaces the entire file definition. Deleting it restores
the file definition if present. A broken database record never causes fallback.

A new record has a different UUID. Old agent tokens can return 403. Start a
new session if necessary. Explicit `env_from` references require a worker
variable allowed explicitly or by an unshadowed direct file definition.
Database credentials grant no implicit access to worker variables.
