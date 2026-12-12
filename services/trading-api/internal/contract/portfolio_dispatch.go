package contract

import _ "embed"

//go:embed portfolio-research-dispatch.schema.json
var portfolioDispatchSchema []byte

var PortfolioRefreshRequest = compile(portfolioDispatchSchema, "#/$defs/RefreshRequest")
var PortfolioDispatchEvent = compile(portfolioDispatchSchema, "#/$defs/Dispatch")
