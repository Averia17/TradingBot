import { runBridge, upstreamModule } from "./protocol.mjs";

const RESPONSES = "https://api.openai.com/v1/responses";
const AUTH_KEYS = "https://auth.openai.com/.well-known/jwks.json";
const AUTH_REFRESH = "https://auth.openai.com/api/accounts/oauth/token";
const MAX_REPLY_BYTES = 1024 * 1024;

await runBridge(async (request, callParent, source) => {
    const { providerOf } = await upstreamModule(source, "models/providers.js");
    const { provider, model, reasoning } = request;
    if (provider !== "chatgpt" && provider !== "openai") throw new Error("unsupported provider");
    const route = { provider, model, reasoning };
    if (provider === "openai") {
        route.apiKey = process.env.OPENAI_API_KEY;
        if (!route.apiKey) throw new Error("missing provider key");
    }

    const timeout = AbortSignal.timeout(request.timeout_ms);
    let dispatched = false;
    const fetchOnce = async (input, init) => {
        const url = input instanceof Request ? input.url : String(input);
        const method = (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase();
        const signal = AbortSignal.any([timeout, ...(init?.signal ? [init.signal] : [])]);
        signal.throwIfAborted();
        if (url === RESPONSES && method === "POST") {
            if (dispatched) throw new Error("provider call budget exhausted");
            dispatched = true;
            const reply = await callParent({ kind: "authorize_model_call" });
            if (reply.authorized !== true) throw new Error("provider call was not authorized");
        } else if (provider !== "chatgpt" || !(
            (url === AUTH_KEYS && method === "GET") || (url === AUTH_REFRESH && method === "POST")
        )) {
            throw new Error("unexpected provider destination");
        }
        signal.throwIfAborted();
        return fetch(input, { ...init, signal, redirect: "error" });
    };
    const client = providerOf(route).client({
        fetch: fetchOnce,
        ...(provider === "chatgpt" ? { chatgptAuthPath: request.chatgpt_auth_path } : {}),
    });

    let text = "";
    let bytes = 0;
    let usage;
    for await (const chunk of client.stream({
        system: request.system,
        messages: [{ role: "user", text: request.prompt }],
        tools: [],
        sampling: { thinking: true },
        maxOutputTokens: request.max_output_tokens,
        responseFormat: { name: "IntentProposals", schema: request.schema },
    }, timeout)) {
        if (usage !== undefined) throw new Error("provider produced data after its terminal event");
        if (chunk.type === "text") {
            bytes += Buffer.byteLength(chunk.text, "utf8");
            if (bytes > MAX_REPLY_BYTES) throw new Error("provider response exceeded its limit");
            text += chunk.text;
        } else if (chunk.type === "finish" && chunk.reason === "stop") {
            usage = chunk.usage;
        } else if (chunk.type !== "reasoning") {
            throw new Error("provider did not return a completed structured response");
        }
    }
    if (!dispatched || !text || usage === undefined) throw new Error("incomplete provider response");
    return { text, usage };
});
