import { runBridge, upstreamModule } from "./protocol.mjs";

const MODEL_ORIGINS = {
    openai: "https://api.openai.com",
    chatgpt: "https://api.openai.com",
    anthropic: "https://api.anthropic.com",
    google: "https://generativelanguage.googleapis.com",
    deepseek: "https://api.deepseek.com",
    openrouter: "https://openrouter.ai",
    tauric: "https://api.tauric.ai",
};
const AUTH_REQUESTS = new Set([
    "GET https://auth.openai.com/.well-known/jwks.json",
    "POST https://auth.openai.com/api/accounts/oauth/token",
]);

await runBridge(async (request, callParent, source, version) => {
    const route = request.route;
    const { provider } = route;
    if (provider === "openai-compatible") {
        if (process.env.TRADINGBOT_MODEL_KEY) route.apiKey = process.env.TRADINGBOT_MODEL_KEY;
        route.thinking = "none";
        route.sampling = { thinking: {}, plain: {} };
    } else if (provider !== "chatgpt") {
        route.apiKey = process.env.TRADINGBOT_MODEL_KEY;
        if (!route.apiKey) throw new Error("missing provider key");
    }
    const timeout = AbortSignal.timeout(request.timeout_ms);
    let dispatched = 0;
    const boundFetch = async (input, init) => {
        const url = new URL(input instanceof Request ? input.url : String(input));
        const method = (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase();
        const signal = AbortSignal.any([timeout, ...(init?.signal ? [init.signal] : [])]);
        signal.throwIfAborted();
        const expected = provider === "openai-compatible"
            ? url.href === new URL(`${route.baseURL.replace(/\/+$/, "")}/chat/completions`).href
            : url.origin === MODEL_ORIGINS[provider];
        if (method === "POST" && expected) {
            const reply = await callParent({ kind: "authorize_model_call" });
            if (reply.authorized !== true) throw new Error("model call denied");
            dispatched++;
        } else if (provider !== "chatgpt" || !AUTH_REQUESTS.has(`${method} ${url.href}`)) {
            throw new Error("unexpected model destination");
        }
        signal.throwIfAborted();
        return fetch(input, { ...init, signal, redirect: "error" });
    };
    const auth = request.chatgpt_auth_path ? { chatgptAuthPath: request.chatgpt_auth_path } : {};
    if (request.schema) {
        const { providerOf } = await upstreamModule(source, "models/providers.js");
        const client = providerOf(route).client({ fetch: boundFetch, ...auth });
        let text = "";
        let bytes = 0;
        let usage;
        for await (const chunk of client.stream({
            system: request.system,
            messages: [{ role: "user", text: request.prompt }],
            tools: [],
            sampling: { thinking: true },
            maxOutputTokens: 4096,
            responseFormat: { name: request.schema_name, schema: request.schema },
        }, timeout)) {
            if (chunk.type === "text") {
                bytes += Buffer.byteLength(chunk.text, "utf8");
                if (bytes > 1024 * 1024) throw new Error("structured reply exceeded its size limit");
                text += chunk.text;
            } else if (chunk.type === "finish" && chunk.reason === "stop") {
                usage = chunk.usage;
            } else if (chunk.type !== "reasoning") {
                throw new Error("incomplete structured response");
            }
        }
        if (!text.trim() || !usage || !dispatched) throw new Error("incomplete model response");
        return { text, usage: [usage] };
    }

    const [{ createEngine, dataProviders }, { DEFAULT_LIMITS }] = await Promise.all([
        upstreamModule(source, "engine/factory.js"),
        upstreamModule(source, "contracts/limits.js"),
    ]);
    const clock = () => new Date(request.as_of);
    const limits = structuredClone(DEFAULT_LIMITS);
    limits.question = { steps: 8, timeMs: request.timeout_ms, tokens: 50_000 };
    limits.output = { stepTokens: 4096, finalTokens: 4096 };
    const engine = createEngine({
        model: route,
        providers: dataProviders(provider === "tauric" ? { tauricKey: route.apiKey } : {}, clock),
        catalog: { agents: [], skills: [] },
        contextWindow: 32_768,
        limits,
        today: clock(),
        version,
        fetch: boundFetch,
        ...auth,
    });
    const turn = engine.ask(request.prompt, { signal: timeout });
    const usage = [];
    let sources = [];
    for await (const { event } of turn.events) {
        if (event.type === "model.step.completed") usage.push(event.usage);
        if (event.type === "turn.completed") sources = event.sources ?? [];
    }
    const outcome = await turn.outcome;
    if (outcome.status !== "completed" || !outcome.answer.trim() || !dispatched) {
        throw new Error("incomplete research turn");
    }
    return { text: outcome.answer, usage, sources };
});
