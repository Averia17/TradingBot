import { resolve } from "node:path";
import { createInterface } from "node:readline";
import { pathToFileURL } from "node:url";

export function upstreamModule(source, relativeDistPath) {
    return import(pathToFileURL(resolve(source, "dist", relativeDistPath)).href);
}

export class BridgeFailure extends Error {
    constructor(code, modelDispatched, httpStatus = null, providerError = null) {
        super(code);
        this.diagnostic = { code, model_dispatched: modelDispatched, http_status: httpStatus };
        if (providerError && Object.keys(providerError).length) this.diagnostic.provider_error = providerError;
    }
}

export async function runBridge(run) {
    const stream = createInterface({ input: process.stdin, crlfDelay: Infinity });
    const lines = stream[Symbol.asyncIterator]();
    const read = async () => {
        const { value, done } = await lines.next();
        if (done) throw new Error("bridge input closed");
        return JSON.parse(value);
    };
    const send = async (value) => {
        await new Promise((resolve, reject) => {
            process.stdout.write(`${JSON.stringify(value)}\n`, (error) => {
                if (error) reject(error);
                else resolve();
            });
        });
    };
    let id = 0;
    let pending = false;
    const callParent = async (request) => {
        if (pending) throw new Error("concurrent bridge call");
        pending = true;
        try {
            await send({ type: "call", id: ++id, request });
            const reply = await read();
            if (reply.type !== "reply" || reply.id !== id || !reply.response) {
                throw new Error("invalid bridge reply");
            }
            return reply.response;
        } finally {
            pending = false;
        }
    };
    try {
        const first = await read();
        if (first.type !== "start" || !first.request) throw new Error("invalid bridge start");
        const [, , source, version] = process.argv;
        const result = await run(first.request, callParent, source, version);
        await send({ type: "complete", result });
    } catch (error) {
        // Only errors constructed at our boundary may cross it. Upstream text may contain secrets.
        if (error instanceof BridgeFailure) {
            await send({ type: "failure", ...error.diagnostic }).catch(() => {});
        }
        process.exitCode = 1;
    } finally {
        stream.close();
        process.stdin.destroy();
    }
}
