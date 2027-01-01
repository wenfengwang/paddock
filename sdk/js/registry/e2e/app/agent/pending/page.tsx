// SPDX-License-Identifier: Apache-2.0

import { Pending } from "./pending";

export default function PendingPage() {
  return <Pending agentId={process.env.PADDOCK_AGENT_ID!} />;
}
