package contract

import (
	"bytes"
	_ "embed"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed paper-apply.schema.json
var paperApplySchema []byte

//go:embed paper-replay.schema.json
var paperReplaySchema []byte

//go:embed research-job.schema.json
var researchJobSchema []byte

//go:embed paper-quote-tape.schema.json
var paperQuoteTapeSchema []byte

var PaperRiskPolicy, PaperMarks, PaperApplication, PaperFixtureQuote, PaperReviewSchedule, PaperQuotePin, PaperEntrySchedule, PaperEntrySelection, PaperQuoteTape = compilePaperContracts()

func compilePaperContracts() (policy, marks, request, quote, review, pin, entry, selection, tape *jsonschema.Schema) {
	const root = "https://tradingbot.local/contracts/"
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	for name, body := range map[string][]byte{
		"paper-apply.schema.json":      paperApplySchema,
		"paper-account.schema.json":    paperSchema,
		"paper-quote-tape.schema.json": paperQuoteTapeSchema,
		"paper-replay.schema.json":     paperReplaySchema,
		"portfolio.schema.json":        portfolioSchema,
		"research-job.schema.json":     researchJobSchema,
	} {
		value, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
		if err != nil {
			panic(err)
		}
		if err := compiler.AddResource(root+name, value); err != nil {
			panic(err)
		}
	}
	load := func(ref string) *jsonschema.Schema {
		schema, err := compiler.Compile(root + ref)
		if err != nil {
			panic(err)
		}
		return schema
	}
	const apply = "paper-apply.schema.json#/$defs/"
	return load(apply + "Policy"), load(apply + "Marks"), load(apply + "Request"),
		load("paper-replay.schema.json#/$defs/Quote"), load(apply + "ReviewScheduleRequest"), load(apply + "QuotePin"),
		load(apply + "EntryScheduleRequest"), load(apply + "EntrySelection"), load("paper-quote-tape.schema.json")
}
