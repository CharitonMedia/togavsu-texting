# Texting

A Togavsu marketplace module for two-way client texting. docs/SPEC.md holds the
requirements. Provider contracts are in docs/contracts.

- `go run ./cmd/texting serve` runs the module.
- `go run ./cmd/texting package` writes the signed package.
- `go test -p 1 ./...` runs the unit tests. Set `TOGAVSU_TEST_DATABASE_URL` to
  a Postgres database to run the acceptance suite in acceptance/.

Parts that wait on core changes are held in package/pending.yaml.

Release by matter doesn't work yet. The core doesn't tell modules when a matter is
being deleted, so Texting refuses to release a matter's texts and keeps them. Release
by file works. See "Not working yet" in docs/SPEC.md.
