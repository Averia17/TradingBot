package solana_balance

const (
	XStockNVDAMint = "Xsc9qvGR1efVDFGLrVsmkzv3qi45LTBjeUKSPmx9qEh"
	XStockTSLAMint = "XsDoVfqeBukxuZHWhdvWHBhgEHjGNst4MLodqsJHzoB"
)

// xStockSymbols pins the Solana deployments published by the xStocks issuer
// for the 16 selected live equities. A mint identity alone grants no execution
// rights. Route approval separately pins token state and transaction accounts.
// Source: https://api.backed.fi/api/v2/public/assets/{symbol} (2026-12-03).
var xStockSymbols = map[string]string{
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
