# AGENTS.md

Read [README.md](README.md).

# Environment
* Go 1.27

# General rules
* Do not preserve backward compatibility.
* Choose the simplest implementation that fully meets the current requirements.
* Prefer established, well-maintained libraries over custom implementations.
* Fix the cause, not the symptom.
* Suggest best practices, even if they may require refactoring.

# Development workflow
* Always write a comprehensive test suite covering the implementation alongside the implementation itself.
* API-first workflow: spec, `make generate`, implementation, tests.
* Run `make fix gofix check` after completing the implementation.
* Pull requests:
  * Make sure CI passes before merging.
  * Request a review from `@OrpheusReview` on every PR.
* PR reviews:
  * Evaluate each comment and address constructive feedback.
  * Wait for the review to finish before pushing changes. A new push resets the review.
  * Reply to every comment, resolve each thread, then request another review.
  * Aim for a review with no new comments. Limit each PR to 7 review rounds.

# Harness history
* Identify compactions by their committed native records. Preserve a known position when a later snapshot cannot establish the index.

# Database and migrations
* Use sqlc for database queries and Goose for migrations.
* Edit SQL in `internal/store/queries/`, then run `make generate`; do not edit `internal/store/db/` by hand.
* Keep data changes and DDL operations in separate migrations.
* On live tables, build indexes concurrently in a separate nontransactional Goose migration. Add replacement CHECK constraints with `NOT VALID`, validate under the weaker lock, then drop the old constraint in a short catalog change.
* Test new migrations in both directions against the test database.

# Docs
* Write documentation in English.
* Follow the principles of Maxim Ilyakhov's "Write, Cut": be concise without losing substance.
* Prefer clear structure, diagrams, and lists over long blocks of text.
