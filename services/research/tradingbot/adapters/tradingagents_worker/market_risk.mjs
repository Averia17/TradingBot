import { runBridge, upstreamModule } from "./protocol.mjs";

const DAY_MS = 86_400_000;
const MAX_GAP_MS = 7 * DAY_MS;
const SESSIONS_PER_YEAR = 252;

function sessionTime(day) {
    if (typeof day !== "string" || !/^\d{4}-\d{2}-\d{2}$/.test(day)) return NaN;
    const instant = Date.parse(day);
    return Number.isFinite(instant) && new Date(instant).toISOString().slice(0, 10) === day
        ? instant : NaN;
}

function readSeries(symbol, history, asOf) {
    if (!Array.isArray(history?.closes) || history.closes.length > 126) return null;
    const historyAfter = history.history_after === undefined ? -Infinity : sessionTime(history.history_after);
    if (Number.isNaN(historyAfter)) return null;
    const dates = [];
    const values = [];
    let previous = null;
    for (const point of history.closes) {
        if (!Array.isArray(point) || point.length !== 2) return null;
        const [date, close] = point;
        const time = sessionTime(date);
        if (!Number.isFinite(time) || time > asOf) return null;
        if (time <= historyAfter) continue;
        const price = Number(close);
        if (typeof close !== "string" ||
            !/^\d{1,20}\.\d{8}$/.test(close) || !Number.isFinite(price) || price <= 0 ||
            (previous !== null && (time <= previous || time - previous > MAX_GAP_MS))) return null;
        dates.push(date);
        values.push(price);
        previous = time;
    }
    if (previous === null || asOf - previous > MAX_GAP_MS || dates.at(-1) !== history.last_session) return null;
    return { label: symbol, dates, values, perYear: SESSIONS_PER_YEAR };
}

function riskSummary(risk) {
    return {
        status: "available",
        from: risk.from,
        to: risk.to,
        returns: risk.returns,
        historical_return_pct: risk.total_return_pct,
        annualized_volatility_pct: risk.volatility_pct,
        max_drawdown_pct: risk.max_drawdown?.depth_pct ?? 0,
        warnings: risk.notes.filter((note) => note.includes("unadjusted split")),
    };
}

function commonDates(series, asOf, sharedReturns) {
    const shared = sharedReturns(series);
    if ("error" in shared || asOf - sessionTime(shared.dates.at(-1)) > MAX_GAP_MS || shared.dates.some((day, i) =>
        i > 0 && sessionTime(day) - sessionTime(shared.dates[i - 1]) > MAX_GAP_MS)) return null;
    return shared.dates;
}

function weightedRisk(series, positions, cash, dates, benchmark, portfolioRiskOf) {
    const holdings = series.map((one) => ({ series: one, weight: Number(positions[one.label] ?? 0) }));
    if (Number(cash) > 0) holdings.push({
        series: { label: "cash", dates, values: dates.map(() => 1), perYear: SESSIONS_PER_YEAR },
        weight: Number(cash),
    });
    return portfolioRiskOf(holdings, { benchmark });
}

function portfolioSummary(positions, cash, series, asOf, benchmark, sharedReturns, portfolioRiskOf) {
    const symbols = Object.keys(positions);
    if (!symbols.length) return { status: "cash_only" };
    const missing = symbols.filter((symbol) => !series.has(symbol));
    if (missing.length) return { status: "missing_position_history", symbols: missing };
    const held = symbols.map((symbol) => series.get(symbol));
    const dates = commonDates(held, asOf, sharedReturns);
    if (!dates) return { status: "insufficient_shared_history" };
    const result = weightedRisk(held, positions, cash, dates, benchmark, portfolioRiskOf);
    if ("error" in result) return { status: "insufficient_shared_history" };
    return {
        ...riskSummary(result.risk),
        holdings: result.holdings.map(({ label, weight, variance_share_pct }) => ({ label, weight, variance_share_pct })),
        correlation: result.correlation,
        ...(result.benchmark && { beta_vs_spy: result.benchmark.beta }),
    };
}

function tradeComparison(positions, cash, after, series, asOf, sharedReturns, portfolioRiskOf) {
    const symbols = [...new Set([...Object.keys(positions), ...Object.keys(after.positions)])];
    const missing = symbols.filter((symbol) => !series.has(symbol));
    if (missing.length) return { status: "missing_position_history", symbols: missing.sort() };
    const aligned = symbols.map((symbol) => series.get(symbol));
    const dates = commonDates(aligned, asOf, sharedReturns);
    if (!dates) return { status: "insufficient_shared_history" };
    const before = weightedRisk(aligned, positions, cash, dates, undefined, portfolioRiskOf);
    const proposed = weightedRisk(aligned, after.positions, after.cash, dates, undefined, portfolioRiskOf);
    if ("error" in before || "error" in proposed) return { status: "insufficient_shared_history" };
    const metrics = ({ risk }) => ({
        annualized_volatility_pct: risk.volatility_pct,
        max_drawdown_pct: risk.max_drawdown?.depth_pct ?? 0,
    });
    return {
        status: "available", from_date: dates[0], to_date: dates.at(-1), returns: dates.length - 1,
        before: metrics(before), after: metrics(proposed),
    };
}

await runBridge(async ({ as_of, symbols, histories, positions, cash, benchmark, after }, _callParent, source) => {
    const asOf = Date.parse(as_of);
    const [{ riskOf, relativeOf }, { portfolioRiskOf, sharedReturns }] = await Promise.all([
        upstreamModule(source, "compute/risk.js"),
        upstreamModule(source, "compute/portfolio.js"),
    ]);
    const reference = readSeries("SPY", benchmark, asOf) ?? undefined;
    const benchmarkRisk = reference && riskOf(reference);
    const series = new Map();
    const instruments = Object.fromEntries(symbols.map((symbol) => {
        const history = Object.hasOwn(histories, symbol) ? histories[symbol] : undefined;
        const one = readSeries(symbol, history, asOf);
        if (!one) return [symbol, { status: history ? "invalid_or_stale_history" : "adjusted_history_unavailable" }];
        const result = riskOf(one);
        if ("error" in result) return [symbol, { status: "insufficient_history", closes: one.values.length }];
        series.set(symbol, one);
        const relative = reference && !after && relativeOf(one, reference);
        return [symbol, {
            ...riskSummary(result),
            ...(relative && !("error" in relative) && { relative_to_spy: {
                from: relative.from, to: relative.to, returns: relative.returns,
                beta: relative.beta, correlation: relative.correlation, excess: relative.excess,
            } }),
        }];
    }));
    if (after) return tradeComparison(positions, cash, after, series, asOf, sharedReturns, portfolioRiskOf);
    return {
        instruments,
        benchmark: { symbol: "SPY", ...(benchmarkRisk && !("error" in benchmarkRisk)
            ? riskSummary(benchmarkRisk) : { status: "adjusted_history_unavailable" }) },
        portfolio: portfolioSummary(positions, cash, series, asOf, reference, sharedReturns, portfolioRiskOf),
    };
});
