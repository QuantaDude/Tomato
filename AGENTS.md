# AGENTS.md

Tomato Live: order dispatch and live tracking backend.
Go, chi, pgx (raw SQL, no ORM), PostgreSQL, Redis, asynq.

## Read these first, in this order

1. `docs/PROBLEM.md`: the competition brief, verbatim. Never edit it. If anything else conflicts with it, the brief wins.
2. `ARCHITECTURE.md`: the design. Follow it. If you think it is wrong, say so in your report and in `docs/DECISIONS.md`. Do not deviate silently.
3. `docs/MILESTONES.md`: the work breakdown. Do **only** the step named in the prompt ("Step 5" means the fifth entry there, not the brief's M5).
4. `docs/DECISIONS.md`: assumptions where the brief is silent. Add yours. Do not contradict an existing one without flagging it.

## How work is delivered

You work in a sandbox that can clone this repo but cannot push. The deliverable is a patch file.

1. Clone fresh every session: `git clone https://github.com/QuantaDude/Tomato`. Never assume the state of an earlier session. Branch from `main` as `step<N>-<slug>`.
2. Commit in small logical steps with clear messages.
3. Export one file: `git format-patch --stdout main..HEAD > step<N>-<slug>.patch`, and give it to me as a downloadable file.
4. Prove it applies: clone again into a temporary directory, run `git am --3way < step<N>-<slug>.patch`, and run the checks below on **that copy**, not on your working tree.
5. Stay in scope. Do not reformat unrelated files, rename things the step does not mention, or add features from later steps. Never commit secrets, binaries or a `vendor/` directory.

## Verification: be honest about it

Start by checking what you can run: `go version`, `which psql redis-server`. Say so up front if Go or the services are missing.

Run what you can: `sh scripts/check-comments.sh`, `gofmt -l .`, `go vet ./...`, `go build ./...`, `go test -race ./...`. If a command was not run, write **NOT RUN** and the reason. Never write that something passes unless you ran it. Paste the command and the last lines of its output.

If you cannot compile, re-read every import, function signature and SQL column name against the real source before finishing. Check library APIs with `go doc` or the module source in the module cache. Do not write them from memory (asynq, pgx, chi and golang-jwt have all changed shape over time).

## Rules the code must follow

- **Dispatch never runs inside an HTTP request.** Handlers enqueue; the worker dispatches.
- **Postgres decides, Redis is disposable.** Never rely on Redis for assignment or capacity correctness.
- **No read-then-write for assignment or capacity.** Use conditional `UPDATE ... WHERE`, check rows affected, and keep the `CHECK` and unique-index backstops. Never remove a constraint to make a test pass.
- **Lock order is always order, then offer, then rider.** Use `SELECT ... FOR UPDATE` on the order row first.
- **All transactions go through one `withTx` helper** that rolls back unless the function returns nil.
- **Offer expiry uses the database clock** (`now()`), not the app clock.
- **Money is `NUMERIC(12,2)`**, handled as a decimal string, never `float64`.
- **JWT `sub` is `users.id`**, which is also the customer, restaurant or rider id. Parse it as a UUID and compare UUIDs, not strings. Every `:id` route checks ownership as well as role.
- **One error format** (see `ARCHITECTURE.md` section 4). Never leak SQL or internal errors to clients.
- **Webhook:** read the raw body before parsing, use `hmac.Equal`, enforce the timestamp window.
- **Test hooks are exact.** Paths, header names, body shapes and the secret in `docs/PROBLEM.md` must not change.
- **Code comments are 3 lines at most**, in every language (Go, SQL, shell). Explain why, not what. If it needs more, put it in `ARCHITECTURE.md` or `docs/DECISIONS.md`. Do not use `/* */` blocks for prose.
- New code uses idiomatic Go names. Do not mass-rename existing code unless the step says so.
- Add a dependency only if needed, and list it in your report.
- You are free to edit the Makefile, Dockerfile, compose.yaml only if needed or adds convenience.

## Migrations

`000001` to `000003` may already be applied in real databases. **Never edit an existing migration.** Schema changes go in a new numbered pair, `NNNNNN_name.up.sql` and `.down.sql`. Each file keeps `BEGIN;` and `COMMIT;` on their own lines, because `scripts/migrate.sh` strips them to add its own bookkeeping. Test both directions with `scripts/migrate.sh up|down` on a scratch database.

## Definition of done for a step

- Builds, vets, is `gofmt`-clean, and passes `scripts/check-comments.sh`.
- New behaviour has tests. Anything concurrent has a race test.
- `api/openapi.yaml` updated if any endpoint changed.
- `ARCHITECTURE.md` updated only if the design changed, and you say so.
- `docs/DECISIONS.md` updated with any assumption you made.

## Final report (always, in this format)

1. **What changed:** files and behaviour, briefly.
2. **Verified:** commands run and results.
3. **Not verified:** everything marked NOT RUN, and why.
4. **Assumptions and deviations:** anything not in the brief, `ARCHITECTURE.md` or `DECISIONS.md`.
5. **Please check by hand:** the two or three places most likely to be wrong.
6. **Apply with:** `git am --3way < step<N>-<slug>.patch`
