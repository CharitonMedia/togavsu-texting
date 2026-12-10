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
change of a text on a matter, whatever runs the SQL. They still let a core matter merge
move a conversation and its record files from the merged matter to the surviving one,
since the texts stay on a matter and are never deleted; taking a conversation off its
matter is refused. The section "Texts kept as records" in docs/SPEC.md has the
design.

Each picture a client texts in is fetched through the provider's media operation and
saved in Texting (staged, then filed on the matter once there is one). Only after the
bytes are saved does Texting call the provider's media_filed for that picture, so the
provider can delete its own copy; until then the provider keeps it and answers every
media call with the file. A failed media_filed is tried again on every processor pass
until the provider answers ok, and never holds up filing. A provider built before
media_filed existed doesn't offer it, so Texting counts those pictures as confirmed.

A reply in a conversation goes from that conversation's firm number, through the
provider that owns it, while that provider is linked. Once it is no longer linked, the
reply goes through the provider the Provider setting picks, from that provider's number
assigned to the sender (else a shared one). That opens or continues the conversation
between the new firm number and the same client number, on the same contact and matter,
and the earlier conversation's thread shows a note that texts to this client now go from
the new number. A repeat of a send whose first try never finished goes the same way. With
no linked provider to pick, the reply is refused as texting_off and nothing is sent.

go.mod pins core main at e7b34b32, which has the core's record files, so record filing
builds and runs without a local go.work.
