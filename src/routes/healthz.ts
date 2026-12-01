import { createFileRoute } from "@tanstack/react-router";
import { healthz } from "@/lib/relay/handler.server";

export const Route = createFileRoute("/healthz")({
  server: {
    handlers: {
      GET: async () => healthz(),
    },
  },
});
