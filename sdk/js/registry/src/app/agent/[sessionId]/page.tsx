import { Session } from "./session";

export default async function SessionPage({ params }: { params: Promise<{ sessionId: string }> }) {
  const { sessionId } = await params;
  return <Session agentId={process.env.PADDOCK_AGENT_ID!} sessionId={sessionId === "new" ? null : sessionId} />;
}
