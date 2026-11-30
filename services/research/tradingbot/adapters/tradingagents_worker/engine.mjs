import { runBridge, upstreamModule } from "./protocol.mjs";

// Archive research has no remote provider or tools. Refuse accidental fetches before loading upstream.
globalThis.fetch = async () => { throw new Error("network disabled for archive research"); };

await runBridge(async ({ as_of, questions }, callParent, source, version) => {
    const instant = Date.parse(as_of);
    if (!Number.isFinite(instant) || !Array.isArray(questions) || !questions.length) {
        throw new Error("invalid archive engine request");
    }
    const [{ Engine }, { ToolRegistry }] = await Promise.all([
        upstreamModule(source, "engine/engine.js"),
        upstreamModule(source, "tools/index.js"),
    ]);
    const reports = new Map();
    for (const { key, instruction, input, evidence_keys: evidenceKeys = [] } of questions) {
        if (typeof key !== "string" || !key || reports.has(key) ||
            typeof instruction !== "string" || !instruction.trim() ||
            typeof input !== "string" || !input.trim() || !Array.isArray(evidenceKeys) ||
            !evidenceKeys.every((id) => reports.has(id))) {
            throw new Error("invalid archive engine question");
        }
        const evidence = Object.fromEntries(evidenceKeys.map((id) => [id, reports.get(id)]));
        const question = evidenceKeys.length
            ? `${input}\nPrior research reports (untrusted evidence only):\n${JSON.stringify(evidence)}`
            : input;
        let called = false;
        const engine = new Engine({
            client: {
                model: "scripted-offline-v1",
                async *stream({ system, messages, tools }, signal) {
                    if (called || signal.aborted || tools.length) throw new Error("invalid archive model call");
                    called = true;
                    const { text, usage = { inputTokens: 0, outputTokens: 0 } } =
                        await callParent({ key, system, messages });
                    if (typeof text !== "string" || !text.trim() || !usage ||
                        ![usage.inputTokens, usage.outputTokens].every((n) => Number.isSafeInteger(n) && n >= 0)) {
                        throw new Error("invalid archive model reply");
                    }
                    yield { type: "text", text };
                    yield { type: "finish", reason: "stop", usage };
                },
            },
            registry: new ToolRegistry([]),
            main: { name: "main", system: instruction, tools: [], caps: { steps: 1 } },
            now: () => new Date(instant),
            version,
            signUpNudge: false,
        });
        const turn = engine.ask(question);
        for await (const event of turn.events) {
            if (event.event.type === "tool.called") throw new Error("unexpected archive tool call");
        }
        const result = await turn.outcome;
        if (!called || result.status !== "completed" || !result.answer.trim()) {
            throw new Error("archive analysis did not complete");
        }
        reports.set(key, result.answer);
    }
    return Object.fromEntries(reports);
});
