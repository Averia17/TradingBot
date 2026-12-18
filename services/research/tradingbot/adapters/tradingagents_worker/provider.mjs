import { setTimeout as wait } from "node:timers/promises";
import { BridgeFailure, runBridge, upstreamModule } from "./protocol.mjs";

const RESPONSES = "https://api.openai.com/v1/responses";
const AUTH_KEYS = "https://auth.openai.com/.well-known/jwks.json";
const AUTH_REFRESH = "https://auth.openai.com/api/accounts/oauth/token";
const MAX_REPLY_BYTES = 1024 * 1024;
const MAX_ERROR_BYTES = 16 * 1024;
const ERROR_CODES = new Set([
    "content_policy_violation", "context_length_exceeded", "credit_balance_exhausted",
    "insufficient_quota", "invalid_api_key", "invalid_json_schema", "invalid_request_error",
    "invalid_type", "invalid_value", "missing_required_parameter", "model_not_found",
    "organization_spend_limit_exceeded", "rate_limit_exceeded", "server_error", "slow_down",
    "unknown_parameter", "unsupported_parameter", "unsupported_value",
]);
const ERROR_TYPES = new Set(["invalid_request_error", "rate_limit_error", "server_error"]);
const ERROR_PARAMETERS = new Set([
    "input", "instructions", "max_output_tokens", "model", "reasoning", "reasoning.effort",
    "response_format", "response_format.json_schema", "service_tier", "store", "stream",
    "temperature", "text", "text.format", "text.format.name", "text.format.schema",
    "tools", "top_p",
]);

async function providerError(response) {
    const details = {};
    const id = response.headers.get("x-request-id") ?? "";
    if (/^(?:req_[0-9a-f]{24,64}|[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})$/i.test(id)) {
        details.request_id = id;
    }
    let reader;
    try {
        // Inspect only a bounded copy. The pinned client still receives its original response.
        reader = response.clone().body?.getReader();
        if (!reader) return details;
        const bytes = new Uint8Array(MAX_ERROR_BYTES);
        let length = 0;
        while (true) {
            const { done, value } = await reader.read();
            if (done) break;
            if (length + value.byteLength > bytes.length) return details;
            bytes.set(value, length);
            length += value.byteLength;
        }
        const data = JSON.parse(new TextDecoder("utf-8", { fatal: true }).decode(bytes.subarray(0, length)));
        const error = data?.error ?? data?.detail ?? data;
        if (ERROR_CODES.has(error?.code)) details.code = error.code;
        if (ERROR_TYPES.has(error?.type)) details.type = error.type;
        if (ERROR_PARAMETERS.has(error?.param)) details.parameter = error.param;
        const message = typeof error === "string" ? error : error?.message;
        if (!details.code && typeof message === "string") {
            if (message.startsWith("Invalid schema for response_format ")) {
                details.code = "invalid_json_schema";
            }
            const unsupported = /^Unsupported (parameter|value): ['"]([^'"]+)['"](?:[.:\s]|$)/.exec(message);
            if (unsupported) {
                details.code = unsupported[1] === "parameter" ? "unsupported_parameter" : "unsupported_value";
                if (!details.parameter && unsupported[1] === "parameter" && ERROR_PARAMETERS.has(unsupported[2])) {
                    details.parameter = unsupported[2];
                }
            }
        }
    } catch {
        // Some gateways omit JSON; the HTTP status and any request ID still identify the failure.
    } finally {
        // Awaiting cancellation of a clone can wait for the other branch to be consumed.
        if (reader) void reader.cancel().catch(() => {});
    }
    return details;
}

async function fetchSigningKeys(input, options) {
    // The public key endpoint can briefly refuse reads. Refresh tokens rotate and model requests may be billable.
    for (const delay of [500, 1000]) {
        const response = await fetch(input, options).catch((error) => {
            if (options.signal.aborted || !(error instanceof TypeError)) throw error;
            return null;
        });
        if (response && ![403, 408, 500, 502, 503, 504].includes(response.status)) return response;
        await response?.body?.cancel().catch(() => {});
        await wait(delay, undefined, { signal: options.signal });
    }
    return fetch(input, options);
}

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
    let dispatchRequested = false;
    let dispatched = false;
    let modelStatus = null;
    let modelError = null;
    let authFailure = null;
    let networkFailure = false;
    const fail = (code, status = null) => new BridgeFailure(code, dispatched, status);
    const modelFailure = (code) => new BridgeFailure(code, dispatched, modelStatus, modelError);
    const streamFailure = (kind) => {
        if (timeout.aborted && modelStatus === null) return fail("provider_timeout");
        if (authFailure) return fail(authFailure.code, authFailure.status);
        if (modelStatus === 401 || modelStatus === 403) return modelFailure("provider_auth_rejected");
        if (kind === "context") return modelFailure("provider_context_limit");
        if (kind === "rate_limited" || modelStatus === 429) return modelFailure("provider_rate_limit");
        if (modelStatus === 404) return modelFailure("provider_model_unavailable");
        if (modelStatus !== null) return modelFailure("provider_http_error");
        if (networkFailure) return fail("provider_network_error");
        if (kind === "auth") {
            return fail(dispatched ? "provider_auth_rejected" : "chatgpt_sign_in_required");
        }
        return fail("provider_incomplete_stream");
    };
    const fetchOnce = async (input, init) => {
        const url = input instanceof Request ? input.url : String(input);
        const method = (init?.method ?? (input instanceof Request ? input.method : "GET")).toUpperCase();
        const signal = AbortSignal.any([timeout, ...(init?.signal ? [init.signal] : [])]);
        signal.throwIfAborted();
        const modelRequest = url === RESPONSES && method === "POST";
        const signingKeys = url === AUTH_KEYS && method === "GET";
        const refresh = url === AUTH_REFRESH && method === "POST";
        if (modelRequest) {
            if (dispatchRequested) throw new Error("duplicate dispatch for the same provider invocation");
            dispatchRequested = true;
            const reply = await callParent({ kind: "authorize_model_call" });
            if (reply.authorized !== true) throw new Error("provider call was not authorized");
        } else if (provider !== "chatgpt" || !(signingKeys || refresh)) {
            throw new Error("unexpected provider destination");
        }
        signal.throwIfAborted();
        if (modelRequest) dispatched = true;
        let response;
        try {
            const options = { ...init, signal, redirect: "error" };
            response = signingKeys ? await fetchSigningKeys(input, options) : await fetch(input, options);
        } catch (error) {
            if (modelRequest) networkFailure = true;
            else authFailure = { code: "chatgpt_auth_unavailable", status: null };
            throw error;
        }
        if (!response.ok && response.status >= 400 && response.status <= 599) {
            if (modelRequest) {
                modelStatus = response.status;
                modelError = await providerError(response);
            } else authFailure = {
                code: refresh && [400, 401, 403].includes(response.status)
                    ? "chatgpt_refresh_rejected" : "chatgpt_auth_unavailable",
                status: response.status,
            };
        }
        return response;
    };
    const client = providerOf(route).client({
        fetch: fetchOnce,
        stallMs: request.timeout_ms,
        ...(provider === "chatgpt" ? { chatgptAuthPath: request.chatgpt_auth_path } : {}),
    });

    let text = "";
    let bytes = 0;
    let usage;
    async function* structuredStream(modelRequest, signal) {
        if (dispatchRequested) throw streamFailure(null);
        for await (const chunk of client.stream({
            ...modelRequest,
            responseFormat: { name: "IntentProposals", schema: request.schema },
        }, signal)) {
            if (usage !== undefined) throw fail("provider_incomplete_stream");
            if (chunk.type === "text") {
                bytes += Buffer.byteLength(chunk.text, "utf8");
                if (bytes > MAX_REPLY_BYTES) throw fail("provider_response_too_large");
            } else if (chunk.type === "finish" && chunk.reason === "stop") {
                usage = chunk.usage;
            }
            yield chunk;
        }
    }

    if (request.portfolio_agent) {
        const { runAgent } = await upstreamModule(source, "agents/loop.js");
        const { ToolRegistry } = await upstreamModule(source, "tools/registry.js");
        const outcome = await runAgent({
            name: "main",
            system: request.system,
            tools: [],
            caps: { steps: 1 },
            sampling: { thinking: true },
            maxOutputTokens: request.max_output_tokens,
        }, request.prompt, {
            client: { keepsReasoning: client.keepsReasoning, stream: structuredStream },
            registry: new ToolRegistry([]),
            emit() {},
            signal: timeout,
        });
        if (outcome.finish === "length") throw fail("provider_output_limit");
        if (outcome.finish === "content-filter") throw fail("provider_output_filtered");
        if (!dispatched || outcome.status !== "completed" || outcome.finish !== "stop" ||
            !outcome.answer || usage === undefined) throw streamFailure(outcome.error?.kind);
        return { text: outcome.answer, usage };
    }
    for await (const chunk of structuredStream({
        system: request.system,
        messages: [{ role: "user", text: request.prompt }],
        tools: [],
        sampling: { thinking: true },
        maxOutputTokens: request.max_output_tokens,
    }, timeout)) {
        if (chunk.type === "text") {
            text += chunk.text;
        } else if (chunk.type === "finish") {
            if (chunk.reason === "length") throw fail("provider_output_limit");
            if (chunk.reason === "content-filter") throw fail("provider_output_filtered");
            if (chunk.reason !== "stop") throw streamFailure(null);
        } else if (chunk.type !== "reasoning") {
            throw streamFailure(chunk.type === "error" ? chunk.error?.kind : null);
        }
    }
    if (!dispatched || !text || usage === undefined) throw streamFailure(null);
    return { text, usage };
});
