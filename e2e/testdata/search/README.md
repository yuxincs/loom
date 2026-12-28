# Synthetic document search

These 24 fictional originals have 66 pages of reference OCR and 72 labeled
searches. Each case identifies the document or documents a person wants and
quotes the passage that makes each one relevant. You can inspect the answers
without running Loom.

| Cases | Documents | Pages | Easy | Medium | Hard |
| --- | ---: | ---: | ---: | ---: | ---: |
| [Fieldwork](fieldwork/cases.json) | 10 | 35 | 8 | 10 | 11 |
| [Household](household/cases.json) | 7 | 17 | 4 | 8 | 9 |
| [Journeys](journeys/cases.json) | 7 | 14 | 6 | 8 | 8 |
| Total | 24 | 66 | 18 | 26 | 28 |

The collection ranges from a [locker slip](fieldwork/fstation.md) to an
[eight-page register](fieldwork/fplates.md) and a [14-page, two-column
handbook](fieldwork/ftidebook.md). It includes 14 PDFs with embedded text,
two image-only PDFs, four JPEGs and four PNGs. Related paperwork shares
names, codes, dates and amounts. For example, a plumber's estimate and the
paid invoice distinguish the proposed work from the parts actually fitted.

Queries range from a single token to 28 words. Easy cases typically use an
identifier or a short description. Medium cases combine clues or paraphrase
a fact. Hard cases include misspellings, conflicting memories, near matches
and facts buried in later pages or table rows. Six searches need two results.

## Run from the repository root

Follow the [setup instructions](../../../README.md#verification) for your client.

```sh
go run ./e2e --search-corpus --list
go run ./e2e --search-corpus --http
go run ./e2e --search-corpus --scenario household --web
go run ./e2e --search-corpus
```

The first command checks all files, page counts, citations and case references
without starting clients. The last runs HTTP, Chrome, iPhone and iPad. Each
client uploads the same 24 originals through its normal upload flow, even if
you select just one group. This keeps competing documents in the index. The
runner checks the stored originals, OCR, page ranges and indexing before
sending queries. This suite runs separately from the five-document workflows
and platform regressions in `go run ./e2e`. For a quick check with that smaller
library, `go run ./e2e --scenario refine-search` finds two bills for the same
account and then narrows the results to each bill in turn.

## Interpret the results

The backend performs real indexing and search. The [local fixtures](../../fixtures/models.go)
supply the reference OCR, deterministic word vectors and a reranker that
scores word overlap with the title and snippet. No weights or remote services
are needed. This exercises the pipeline and client behavior. Measuring OCR
accuracy or production model quality requires a separate model evaluation.

- **Retrieval** checks the candidate order sent to the reranker. All labeled
  documents must be in the first two positions.
- **Displayed results** checks the first two IDs observed by the client
  against the scores the provider actually emitted. Exact titles take
  precedence and tied scores retain retrieval order.
- **Relevance** compares both stages with the authored answers. Hit@1 counts
  queries with a relevant first result. The first-two counts use all 78
  document judgments as the denominator for a full run. An ideal result has
  the single answer first, or both answers in the first two slots in either
  order. Every nonideal final result is listed by case ID.

A normal run can pass with final ranking misses. Run
`go run ./e2e --strict-ranking --http` to require an ideal final result for
every case. This implies `--search-corpus` and reports the misses together.
The word-overlap fixture can miss relevant documents, so this command can
exit with a failure even when the client applied every score correctly.

## Read or add a case

Each group has a `cases.json` array. This example distinguishes two stages
of a claim from an earlier water bill.

```json
{
  "id": "claim-history",
  "query": "Find both Brindleweir water statements for leak review WREN728, from the open claim to the approval.",
  "difficulty": "medium",
  "answers": [
    {
      "document": "hwater05",
      "page": 1,
      "quote": "Claim WREN728 is still open. The full debit will go ahead."
    },
    {
      "document": "hwater06",
      "page": 1,
      "quote": "Claim WREN728 was approved on 12 June 2025."
    }
  ],
  "distractors": ["hwater04"]
}
```

1. Pair each synthetic `.pdf`, `.jpg` or `.png` with a UTF-8 `.md` of the same
   stem. Use a unique lowercase slug for the stem. Begin with a unique
   `# Title`. Separate pages with `<!-- page -->` on its own line. The
   [fixture loader](../../fixtures/corpus.go) trims each page and joins them
   with a blank line. Page offsets count Unicode scalar values from zero,
   with exclusive ends.
2. Give every document at least one query where it is the sole answer.
   Use a unique query and a case ID unique within its group. Choose one
   or two distinct answers in that group. Cite a one-based page and a
   verbatim passage from that page. Use `distractors` for plausible
   alternatives in the same group, or `[]` if none apply. These annotations
   help with review and do not restrict the search pool.
3. Derive judgments from the originals and transcripts before running
   search. Keep them independent of model scores. The [Go loader](../../runner/search.go)
   validates the whole corpus, including groups left out by a filter.
4. Review each binary, allow its exact path in [the ignore rules](../../../.gitignore)
   and pin its `shasum -a 256` digest in the [privacy check](../../../script/check-privacy.mjs).
   Run `node script/check-privacy.mjs --worktree` and repeat the HTTP run.
