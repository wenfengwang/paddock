import { Paddock } from "@paddockai/server";
import type { TokenScope } from "@paddockai/client";

const paddock = new Paddock();

interface User {
  id: string;
  name: string;
}

async function requireUser(_req: Request): Promise<User> {
  return { id: "starter-user", name: "Starter user" };
}

async function agentsOf(_user: User): Promise<string[]> {
  return [process.env.PADDOCK_AGENT_ID!];
}

export async function POST(req: Request) {
  const user = await requireUser(req);
  const scope = (await req.json()) as TokenScope;
  const author = { id: user.id, name: user.name };
  const project = paddock.project(process.env.PADDOCK_PROJECT!);
  const token = await project.tokens.create(
    "sessionId" in scope
      ? { session: scope.sessionId, grants: ["sessions:send"], author }
      : { agents: scope.agentIds, grants: ["sessions:manage"], author },
  );
  const mine = await agentsOf(user);
  if (!token.agents.every((id) => mine.includes(id))) {
    return new Response("forbidden", { status: 403 });
  }
  return Response.json(token);
}
