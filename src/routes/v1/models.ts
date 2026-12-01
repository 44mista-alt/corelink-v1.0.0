import { createFileRoute } from "@tanstack/react-router";
import { handle } from "@/lib/relay/handler.server";

export const Route = createFileRoute("/v1/models")({
  server: {
    handlers: {
      GET: async ({ request }) => handle("models", request),
    },
  },
});
