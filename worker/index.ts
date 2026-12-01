// Standalone Cloudflare Worker entry (optional; Lovable uses src/routes/* instead).
import { handle, healthz } from "../src/lib/relay/handler.server";
import { ApiError, errorResponse } from "../src/lib/relay/errors.server";

export default {
  async fetch(request: Request, env: Record<string, string | undefined>): Promise<Response> {
    const { pathname } = new URL(request.url);
    const m = request.method;
    if (m === "POST" && pathname === "/v1/chat/completions") return handle("chat", request, env);
    if (m === "GET" && pathname === "/v1/models") return handle("models", request, env);
    if (m === "GET" && pathname === "/v1/status") return handle("status", request, env);
    if (m === "GET" && pathname === "/healthz") return healthz();
    return errorResponse(new ApiError(404, "not_found", "not found"));
  },
};
