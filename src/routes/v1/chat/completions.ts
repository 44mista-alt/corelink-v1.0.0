import { createFileRoute } from "@tanstack/react-router";
import { handle } from "@/lib/relay/handler.server";

export const Route = createFileRoute("/v1/chat/completions")({
  server: {
    handlers: {
      POST: async ({ request }) => handle("chat", request),
    },
  },
});
