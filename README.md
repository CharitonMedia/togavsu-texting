# Texting

A Togavsu marketplace module for two-way client texting. docs/SPEC.md holds the
requirements. Provider contracts are in docs/contracts.

- `go run ./cmd/texting serve` runs the module.
- `go run ./cmd/texting package` writes the signed package.
- `go test -p 1 ./...` runs the unit tests. Set `TOGAVSU_TEST_DATABASE_URL` to
  a Postgres database to run the acceptance suite in acceptance/.

Parts that wait on core changes are held in package/pending.yaml.

Texts on a matter are never deleted, even when the matter is closed, archived or
deleted. Every text sent or received on a matter is filed in full on the matter as a
record file, with its delivery history and every carrier record the provider passed on.
Texts on no matter can be deleted as spam, and are deleted automatically
unlinked_text_days (default 30) after they arrived. Each conversation on no matter has
an Assign to matter button. Postgres triggers that Texting installs refuse any delete or
change of a text on a matter, whatever runs the SQL; one effect is that the core can't
merge a matter that holds texts. The section "Texts kept as records" in docs/SPEC.md has the
design.

Record filing builds against the core's record file support, which isn't in the
pinned core yet. See "Not working yet" in docs/SPEC.md.
