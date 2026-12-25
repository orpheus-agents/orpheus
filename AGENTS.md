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
  * Request a review from `@OrpheusReview` on every PR.
  * Before merging, wait for CI to pass and `@OrpheusReview` to finish reviewing the latest commit. The only exception to the review requirement is for final fixes after round 7.
* PR reviews:
  * Wait for the review to finish before pushing changes. Pushing changes mid-review cancels it and requires a new review request.
  * Evaluate every comment and fix valid issues. Push the fixes, reply to each comment and resolve each thread. Explain any decisions to decline feedback.
  * If you pushed changes after rounds 1–6, request another review after resolving all threads. If it is unchanged, the completed review still applies.
  * Aim for a review with no findings. Never request more than 7 rounds per PR, including the first review. After round 7, push only fixes for the remaining feedback and wait for CI to pass. Put any other changes in a separate PR.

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
