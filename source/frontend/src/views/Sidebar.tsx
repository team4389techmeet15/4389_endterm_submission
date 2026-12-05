import { useEffect, useRef, useState } from "preact/hooks";
import type { ConversationView } from "../bridge/api";
import { useStore } from "../lib/store";
import { deleteConversation, navigate, renameConversation, store, toast } from "../state/app";
import { hasMod } from "../lib/keys";
import { IChat, IX } from "../verity/icons";

// The reference removes a deleted row after its 300 ms exit motion; 260 ms is its own delay.
const ROW_OUT_MS = 260;

function destination(conv: ConversationView): string {
  return conv.readOnly ? "Read-only" : conv.isHosted ? "Hosted" : "Local";
}

// The Chats list in the sidebar, as the reference's renderChats draws it. Delete offers Undo: the conversation is
// removed from this Mac only when the toast goes away. Delete or Cmd+Backspace on a row deletes it, F2 or a double-click
// on its title renames it, and the arrow keys move between chats. The reference has no rename; these follow the old sidebar.
export function ChatList() {
  const conversations = useStore(store, (s) => s.conversations);
  const route = useStore(store, (s) => s.route);
  const selectedId = route.view === "agent" ? route.conversationId : null;
  const [leaving, setLeaving] = useState<string | null>(null);
  const [hidden, setHidden] = useState<ReadonlySet<string>>(new Set());
  const [restored, setRestored] = useState<string | null>(null);
  const [renaming, setRenaming] = useState<string | null>(null);
  const listRef = useRef<HTMLDivElement>(null);
  const shown = conversations.filter((c) => !hidden.has(c.id));

  function setHiddenId(id: string, on: boolean): void {
    setHidden((prev) => {
      const next = new Set(prev);
      if (on) next.add(id);
      else next.delete(id);
      return next;
    });
  }

  function remove(conv: ConversationView): void {
    setLeaving(conv.id);
    window.setTimeout(() => {
      setLeaving(null);
      setHiddenId(conv.id, true);
      if (selectedId === conv.id) navigate({ view: "agent", conversationId: null });
      toast("Chat deleted", "neutral", {
        label: "Undo",
        run: () => {
          setHiddenId(conv.id, false);
          setRestored(conv.id);
        },
        onExpire: () => void deleteConversation(conv.id, { quiet: true }).finally(() => setHiddenId(conv.id, false)),
      });
    }, ROW_OUT_MS);
  }

  function onKey(e: KeyboardEvent, conv: ConversationView): void {
    const i = shown.findIndex((c) => c.id === conv.id);
    const target = e.key === "ArrowDown" ? shown[i + 1] : e.key === "ArrowUp" ? shown[i - 1] : undefined;
    if (e.key === "F2") {
      e.preventDefault();
      setRenaming(conv.id);
    } else if (e.key === "Delete" || (e.key === "Backspace" && hasMod(e))) {
      e.preventDefault();
      remove(conv);
    } else if (target) {
      e.preventDefault();
      listRef.current?.querySelector<HTMLElement>(`[data-chat="${target.id}"]`)?.focus();
    }
  }

  if (shown.length === 0) {
    return <div id="chatList"><div class="slab" style={{ fontSize: "13px" }}>No chats yet</div></div>;
  }
  return (
    <div id="chatList" ref={listRef}>
      {shown.map((c) =>
        renaming === c.id ? (
          <RenameRow key={c.id} conv={c} onDone={() => setRenaming(null)} />
        ) : (
          <button
            type="button"
            key={c.id}
            class={`ni chat-i${c.id === selectedId ? " on" : ""}${c.id === restored ? " new" : ""}${c.id === leaving ? " out" : ""}`}
            data-chat={c.id}
            data-dest={destination(c).toLowerCase()}
            title={c.name}
            aria-current={c.id === selectedId ? "page" : undefined}
            onClick={() => navigate({ view: "agent", conversationId: c.id })}
            onKeyDown={(e) => onKey(e, c)}
          >
            {c.activeTurn ? <span class="dotlive" aria-label="Generating" /> : <IChat />}
            <span class="t" onDblClick={(e) => { e.stopPropagation(); setRenaming(c.id); }}>{c.name}</span>
            <span class="visually-hidden">, {destination(c)}</span>
            <span
              class="x"
              role="button"
              aria-label="Delete chat"
              onClick={(e) => {
                e.stopPropagation();
                remove(c);
              }}
            >
              <IX size={10} />
            </span>
          </button>
        ),
      )}
    </div>
  );
}

// A chat row in rename mode: Enter or leaving the field saves, Escape cancels.
function RenameRow({ conv, onDone }: { conv: ConversationView; onDone: () => void }) {
  const [draft, setDraft] = useState(conv.name);
  const input = useRef<HTMLInputElement>(null);
  const settled = useRef(false);
  useEffect(() => {
    input.current?.focus();
    input.current?.select();
  }, []);
  const finish = async (save: boolean): Promise<void> => {
    if (settled.current) return;
    settled.current = true;
    if (save && draft.trim() && draft.trim() !== conv.name) await renameConversation(conv.id, draft);
    onDone();
  };
  return (
    <div class="ni chat-i on">
      <IChat />
      <input
        ref={input}
        class="t"
        value={draft}
        maxLength={120}
        aria-label="Conversation name"
        onInput={(e) => setDraft((e.currentTarget as HTMLInputElement).value)}
        onKeyDown={(e) => {
          if (e.key === "Enter") void finish(true);
          if (e.key === "Escape") {
            e.stopPropagation();
            void finish(false);
          }
        }}
        onBlur={() => void finish(true)}
      />
    </div>
  );
}
