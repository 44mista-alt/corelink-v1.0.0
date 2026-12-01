// Type stub for local typechecking only; the real package is provided by the Lovable project.
type Handler = (ctx: { request: Request }) => Promise<Response> | Response;
export const createFileRoute = (_path: string) => (o: { server: { handlers: Record<string, Handler> } }) => o;
