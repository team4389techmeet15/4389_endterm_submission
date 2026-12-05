import { useEffect, useReducer, useRef } from "preact/hooks";

type Listener = () => void;

export interface Store<T> {
  get(): T;
  set(update: Partial<T> | ((prev: T) => Partial<T>)): void;
  subscribe(listener: Listener): () => void;
}

export function createStore<T extends object>(initial: T): Store<T> {
  let state = initial;
  const listeners = new Set<Listener>();
  return {
    get: () => state,
    set(update) {
      const patch = typeof update === "function" ? update(state) : update;
      state = { ...state, ...patch };
      for (const l of [...listeners]) {
        l();
      }
    },
    subscribe(listener) {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
  };
}

// Re-renders the caller whenever the selected slice changes by reference.
export function useStore<T, S>(store: Store<T>, select: (s: T) => S): S {
  const [, bump] = useReducer((n: number) => n + 1, 0);
  const selectRef = useRef(select);
  selectRef.current = select;
  const selected = select(store.get());
  const lastRef = useRef(selected);
  lastRef.current = selected;
  useEffect(() => {
    const check = () => {
      const next = selectRef.current(store.get());
      if (!Object.is(next, lastRef.current)) {
        lastRef.current = next;
        bump(0);
      }
    };
    const unsubscribe = store.subscribe(check);
    // Catch store updates that landed between render and effect subscription.
    check();
    return unsubscribe;
  }, [store]);
  return selected;
}
