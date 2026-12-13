package solana_balance

const (
	MaxXStockPortfolio = 30
	XStockNVDAMint     = "Xsc9qvGR1efVDFGLrVsmkzv3qi45LTBjeUKSPmx9qEh"
	XStockTSLAMint     = "XsDoVfqeBukxuZHWhdvWHBhgEHjGNst4MLodqsJHzoB"
)

// xStockSymbols pins the Solana deployments published by the xStocks issuer
// for the selected watchlist and the original registry. A mint identity grants no execution
// rights. Route approval separately pins token state and transaction accounts.
// Source: https://api.backed.fi/api/v2/public/assets/{symbol} (2026-12-13).
var xStockSymbols = map[string]string{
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
	"XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp": "AAPLx",
	"Xs3eBt7uRfJX8QUs4suhyU8p2M6DoUDrJyWBa8LLZsg": "AMZNx",
	"XsgSaSvNSqLTtFuyWPBhK9196Xb9Bbdyjj4fH3cPJGo": "AVGOx",
	"Xs6B6zawENwAbWVi7w92rjazLuAr5Az59qgWKcNb45x": "BRK.Bx",
	"XsCPL9dNWBMvFtTmwcCA5v3xWPSMEBCszbQdiLLq6aN": "GOOGLx",
	"XshPgPdXFRWB8tP1j82rebb2Q9rPgGX37RuqzohmArM": "INTCx",
	"XsMAqkcKsUewDrzVkait4e5u4y8REgtyS7jWgCpLV2C": "JPMx",
	"XsqE9cRRpzxcGKDXj1BJ7Xmg4GRhZoyY1KpmGSxAWT2": "MCDx",
	"Xsa62P5mvPszXL1krVUnU5ar38bBSVcWAB6fmPCo5Zu": "METAx",
	"XspzcW1PRtgf6Wj92HCiZdjzKCyFekVD8P5Ueh3dRMX": "MSFTx",
	"XsEH7wWfJJu2ZT3UCFeVfALnVA6CP5ur7Ee11KmzVpL": "NFLXx",
	XStockNVDAMint: "NVDAx",
	"XsoBhf2ufR8fTyNSjqfU71DYGaE6Z3SUGAidpzriAA4": "PLTRx",
	XStockTSLAMint: "TSLAx",
	"Xs151QeqTCiuKtinzfRATnUESM2xTU6V9Wy8Vy538ci": "WMTx",
	"XsaHND8sHyfMfsWPj6kSdd5VwvCayZvjYgKmmcNL5qh": "XOMx",
}

// IsXStockMint reports whether mint belongs to the selected Solana universe.
func IsXStockMint(mint string) bool { return xStockSymbols[mint] != "" }

// XStockSymbol returns the issuer's ticker for a registered Solana mint.
func XStockSymbol(mint string) string { return xStockSymbols[mint] }
