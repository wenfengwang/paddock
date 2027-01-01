import type { ReactNode } from "react";
import { Provider } from "@/components/paddock/provider";
import { Conversations } from "./conversations";

export default function AgentLayout({ children }: { children: ReactNode }) {
  const baseUrl = process.env.PADDOCK_BASE_URL;
  if (!baseUrl)
    throw new Error(
      "PADDOCK_BASE_URL is not set: set it to the paddock API's origin, such as http://127.0.0.1:8080, without /v1",
    );
  return (
    <Provider baseUrl={baseUrl}>
      <Conversations agentId={process.env.PADDOCK_AGENT_ID!}>{children}</Conversations>
    </Provider>
  );
}
