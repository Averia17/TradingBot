package jupiter_wallet_setup

import "tradingbot/venue-quotes/internal/solana_balance"

// These mints are approved only for empty token account creation. Each
// Solana deployment was checked against the issuer catalog and mainnet
// Token-2022 mint metadata on 2026-12-13.
// Source: https://api.backed.fi/api/v2/public/assets
var setupOnlySymbols = map[string]string{
	"XsDZMGEU8zadWFCkTtPBoPWYcUX3JHVmghnwf2Mve2q": "ADBEx",
	"XsQZdaWUAGC4R3fgD2N1fupKvJfJq6YM51ccnsLUWFA": "AMATx",
	"XsXcJ6GZ9kVnjqGsjBnktRcuwMBmvKWh8S93RefZ1rF": "AMDx",
	"XsrsM2RgtYxXqxmy4iWgxQJUkkHG1U5wzi74sVNUW8m": "ANETx",
	"XshuHQ6o6SVpUNawvnnTMxsZ4tacZsNgVCLorv7TkFq": "ASMLx",
	"XseQvfvuDT3KHKiwPNW1gcjfHbFjEMVTV5NJzDdNQmu": "BKNGx",
	"XsrB8RyBpbMWm8zCQutdT2n95BgNj4rJFfxuhHFjk2v": "CDNSx",
	"Xs7xXqkcK7K8urEqGg52SECi79dRp2cEKKuYjUePYDw": "CRWDx",
	"Xsr3pdLQyXvDJBFgpR5nexCEZwXvigb8wbPYp4YoNFf": "CSCOx",
	"XsDYSbgLh3T7oh59UmRX1F5WjDgJD3nmzACaG5LR1MB": "EBAYx",
	"XspwhyYPdWVM8XBHZnpS9hgyag9MKjLRyE3tVfmCbSr": "IBMx",
	"XsfodJMz7SyMNsSgATVDcbuMiQDqQoAiRTL1xuyHNUn": "INTUx",
	"XsApJFV9MAktqnAc6jqzsHVujxkGm9xcSUffaBoYLKC": "MAx",
	"XsQLZycSZ7QnBBdBXQaTbQdiUcbRqjNJgyBGAMzhHav": "MUx",
	"XsBnEFd2EtpwBRNVfN8qLZcVUnuqXRaGCSEEFChLfxL": "NOWx",
	"XsjFwUPiLofddX5cWFHW35GCbXcSu1BCUGfxoQAQjeL": "ORCLx",
	"XsQ6NfzzLH8nspjrB9X8R2K64Zz7Tnxqu12juDiMPMW": "PANWx",
	"XsUUG8bjFN2KvzLTpzavvEKdAjMAeLTZiTeAQJ9uhvB": "QCOMx",
	"XsafvsGtzFqqHgTnA3aPC83EAMkacU5mcGtcSayhpVV": "TSMx",
	"XsAsZLF4MmsvS1sDxRMrUz7REjHfwbC9UAMXSRBqgEB": "UBERx",
	"XsqgsbXwWogGJsNcVZ3TyVouy2MbTkfCFhCGGGcQZ2p": "Vx",
}

func SetupOnlySymbol(mint string) string {
	if symbol := setupOnlySymbols[mint]; symbol != "" {
		return symbol
	}
	return solana_balance.XStockSymbol(mint)
}
