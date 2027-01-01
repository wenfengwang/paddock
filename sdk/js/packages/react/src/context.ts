// SPDX-License-Identifier: Apache-2.0

import {
  createContext,
  createElement,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  useSyncExternalStore,
  type ReactElement,
  type ReactNode,
} from "react";
import type { PaddockClient } from "@paddockai/client";
import type { Drafts } from "./drafts";
import { equal, type Emitter } from "./emitter";
import { Registry } from "./registry";
import type { SessionStore } from "./session-store";
import type { SharedStore } from "./watched-store";

const RegistryContext = createContext<Registry | null>(null);
const ScopeContext = createContext<string | null>(null);

export interface PaddockProviderProps {
  /** The app's one client; keep it for the Provider's lifetime. A new client closes every store and reopens them with it. */
  client: PaddockClient;
  children?: ReactNode;
}

/**
 * Holds every store: one per session and one per agent, each with one watch however many hooks read it, and the
 * drafts of each session (composer text and attachments, question drafts, pending sends), which outlive the stores
 * and last until the Provider unmounts.
 */
export function PaddockProvider({ client, children }: PaddockProviderProps): ReactElement {
  const [drafts] = useState(() => new Map<string, Drafts>());
  const registry = useMemo(() => new Registry(client, drafts), [client, drafts]);
  return createElement(RegistryContext.Provider, { value: registry }, children);
}

export interface SessionScopeProps {
  sessionId: string;
  children?: ReactNode;
}

/** Names the session the session hooks inside it read; the nearest scope wins. */
export function SessionScope({ sessionId, children }: SessionScopeProps): ReactElement {
  useRegistry();
  return createElement(ScopeContext.Provider, { value: sessionId }, children);
}

/** The Provider's client, for the calls the hooks do not cover. */
export function usePaddock(): PaddockClient {
  return useRegistry().client;
}

export function useRegistry(): Registry {
  const registry = useContext(RegistryContext);
  if (!registry) throw new Error("paddock hooks must be used inside a PaddockProvider");
  return registry;
}

export function useScopeId(): string | null {
  return useContext(ScopeContext);
}

export function useOpen<T extends SharedStore | null>(store: T): T {
  useEffect(() => store?.acquire(), [store]);
  return store;
}

export function useScopedStore(): SessionStore {
  const registry = useRegistry();
  const id = useScopeId();
  if (id === null) throw new Error("this paddock hook must be used inside a SessionScope");
  return useOpen(registry.session(id));
}

export function useSelect<T>(stores: readonly (Emitter | null)[], select: () => T): T {
  const last = useRef<T | undefined>(undefined);
  const get = (): T => {
    const value = select();
    if (!equal(last.current, value, 1)) last.current = value;
    return last.current as T;
  };
  const subscribe = useCallback((listener: () => void) => {
    const stops = stores.map((store) => store?.subscribe(listener));
    return () => stops.forEach((stop) => stop?.());
  }, stores);
  return useSyncExternalStore(subscribe, get, get);
}

export function useLatest<T>(value: T): { readonly current: T } {
  const latest = useRef(value);
  useEffect(() => {
    latest.current = value;
  });
  return latest;
}
