package jupiter_signing

// ReadinessRequest is disjoint from the JSON signing request.
const ReadinessRequest = "tradingbot-signer-readiness-v1\n"

type Readiness struct {
	BudgetDB bool `json:"signer_budget_db"`
	CDP      bool `json:"coinbase_cdp"`
	Solana   bool `json:"signer_solana_rpc"`
}
