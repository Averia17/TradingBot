package contract

import _ "embed"

//go:embed portfolio-watchlist-http.schema.json
var portfolioWatchlistHTTP []byte

var PortfolioWatchlistChange = compile(portfolioWatchlistHTTP, "#/$defs/Change")
