import { createFileRoute } from "@tanstack/react-router";
import { handle } from "@/lib/relay/handler.server";

export const Route = createFileRoute("/v1/status")({
  server: {
    handlers: {
      GET: async ({ request }) => handle("status", request),
    },
  },
});
