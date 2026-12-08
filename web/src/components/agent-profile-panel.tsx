"use client";

import * as React from "react";
import { Bot, Check, Copy, Loader2, Save } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { Skeleton } from "@/components/ui/skeleton";
import { apiFetch, getAgent, updateAgent, type AgentDetail } from "@/lib/api";
import { useAgentIdFromURL } from "@/hooks/use-agent-id";
import { useLocale } from "@/components/locale-provider";

// AgentProfilePanel is the "Profile" tab inside the Settings dialog —
// the same fields the admin Edit Agent dialog at /agents/page.tsx
// exposes (avatar, name, description, public toggle), gated to the
// agent's owner. Viewers (super_admin browsing or public-link users)
// see read-only fields. The panel reads agentId from the URL via
// useAgentIdFromURL so the dialog component doesn't have to thread
// it through.

export default function AgentProfilePanel() {
  const { tr } = useLocale();
  const agentId = useAgentIdFromURL();
  const [agent, setAgent] = React.useState<AgentDetail | null>(null);
  const [loading, setLoading] = React.useState(true);
  const [saving, setSaving] = React.useState(false);
  const [saved, setSaved] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);

  // Form state — independent from `agent` so users can revert with a
  // refresh and so the Save button can compare-then-write.
  const [name, setName] = React.useState("");
  const [description, setDescription] = React.useState("");
  const [isPublic, setIsPublic] = React.useState(false);
  const [avatar, setAvatar] = React.useState<File | null>(null);
  const [avatarPreview, setAvatarPreview] = React.useState<string | null>(null);
  const [avatarBust, setAvatarBust] = React.useState<number>(0);
  const [linkCopied, setLinkCopied] = React.useState(false);
  const [idCopied, setIdCopied] = React.useState(false);
  const idCopyTimerRef = React.useRef<ReturnType<typeof setTimeout> | null>(null);
  const fileInputRef = React.useRef<HTMLInputElement>(null);

  React.useEffect(() => {
    setIdCopied(false);
    return () => {
      if (idCopyTimerRef.current) clearTimeout(idCopyTimerRef.current);
    };
  }, [agentId]);

  const refresh = React.useCallback(() => {
    if (!agentId) return;
    setLoading(true);
    getAgent(agentId)
      .then((a) => {
        if (!a) {
          setAgent(null);
          return;
        }
        setAgent(a);
        setName(a.name || "");
        setDescription(a.description || "");
        setIsPublic(!!a.isPublic);
      })
      .catch(() => {})
      .finally(() => setLoading(false));
  }, [agentId]);

  React.useEffect(() => {
    refresh();
  }, [refresh]);

  // Revoke blob URLs we own when the file changes or the panel
  // unmounts — without this the page leaks one URL per attachment
  // swap, mostly harmless but eslint flags it on long sessions.
  React.useEffect(() => {
    return () => {
      if (avatarPreview) URL.revokeObjectURL(avatarPreview);
    };
  }, [avatarPreview]);

  const isOwner = agent?.role === "owner";
  const dirty =
    !!agent &&
    (name.trim() !== (agent.name || "") ||
      description.trim() !== (agent.description || "") ||
      isPublic !== !!agent.isPublic ||
      avatar !== null);

  const onPickAvatar = (e: React.ChangeEvent<HTMLInputElement>) => {
    const f = e.target.files?.[0] ?? null;
    setAvatar(f);
    if (avatarPreview) URL.revokeObjectURL(avatarPreview);
    setAvatarPreview(f ? URL.createObjectURL(f) : null);
  };

  const uploadAvatar = async (file: File) => {
    const fd = new FormData();
    fd.append("file", file, "avatar.png");
    await apiFetch(`/api/agents/${agentId}/files`, { method: "POST", body: fd });
    setAvatarBust(Date.now());
  };

  const onSave = async () => {
    if (!agentId || !agent || !isOwner) return;
    if (!name.trim()) {
      setError(tr("Name is required", "名称不能为空"));
      return;
    }
    setSaving(true);
    setError(null);
    try {
      const resp = await updateAgent(agentId, {
        name: name.trim(),
        description: description.trim(),
        isPublic,
      });
      if (resp && (resp.ok === false || resp.error)) {
        setError(resp.error || tr("Failed to update agent", "更新 Agent 失败"));
        return;
      }
      if (avatar) {
        try {
          await uploadAvatar(avatar);
        } catch {
          // Non-fatal: text fields saved, only the avatar upload
          // failed. Keep the saved-pulse so the user knows the
          // primary write went through; the next Save can retry the
          // image.
        }
        setAvatar(null);
        if (avatarPreview) URL.revokeObjectURL(avatarPreview);
        setAvatarPreview(null);
      }
      setSaved(true);
      setTimeout(() => setSaved(false), 1500);
      refresh();
    } finally {
      setSaving(false);
    }
  };

  if (loading) {
    return (
      <div className="p-6 max-w-3xl space-y-4">
        <Skeleton className="h-8 w-32" />
        <Skeleton className="h-20 w-full" />
        <Skeleton className="h-12 w-full" />
        <Skeleton className="h-24 w-full" />
      </div>
    );
  }

  if (!agent) {
    return (
      <div className="p-6 max-w-3xl">
        <p className="text-sm text-muted-foreground">
          {tr("Agent not found.", "未找到该 Agent。")}
        </p>
      </div>
    );
  }

  // Avatar src: the editable preview wins, then a fresh URL bust on
  // upload (so the cached image refreshes), then the canonical avatar
  // route.
  const avatarSrc =
    avatarPreview ||
    `/api/agents/${agent.id}/files/avatar.png${avatarBust ? `?v=${avatarBust}` : ""}`;

  return (
    <div className="p-6 max-w-3xl space-y-6">
      <div className="flex items-center justify-between">
        <div>
          <h2 className="text-2xl font-semibold tracking-tight">
            {tr("Profile", "资料")}
          </h2>
          <p className="text-sm text-muted-foreground mt-1">
            {isOwner
              ? tr("Update your agent's name, description, and avatar.", "更新 Agent 的名称、描述和头像。")
              : tr("Read-only — only the agent owner can edit these fields.", "只读模式 — 只有 Agent 所有者可以编辑这些字段。")}
          </p>
        </div>
        {isOwner && (
          <Button
            onClick={onSave}
            disabled={saving || !dirty || !name.trim()}
            variant={saved ? "outline" : "default"}
            className={saved ? "border-emerald-500/30 text-emerald-600" : ""}
          >
            {saved ? (
              <><Check className="h-4 w-4 mr-2" /> {tr("Saved", "已保存")}</>
            ) : saving ? (
              <><Loader2 className="h-4 w-4 mr-2 animate-spin" /> {tr("Saving…", "正在保存…")}</>
            ) : (
              <><Save className="h-4 w-4 mr-2" /> {tr("Save", "保存")}</>
            )}
          </Button>
        )}
      </div>

      {error && (
        <div className="rounded-md border border-destructive/40 bg-destructive/5 px-3 py-2 text-sm text-destructive">
          {error}
        </div>
      )}

      <div className="rounded-lg border border-border bg-card p-5 space-y-5">
        {/* Avatar + name on the same row, mirrors the admin Edit dialog. */}
        <div className="flex items-start gap-4">
          <button
            type="button"
            onClick={() => isOwner && fileInputRef.current?.click()}
            disabled={!isOwner}
            className="group relative flex size-20 shrink-0 items-center justify-center overflow-hidden rounded-xl border border-dashed bg-muted/40 transition hover:bg-muted disabled:cursor-not-allowed"
            aria-label={tr("Upload avatar", "上传头像")}
          >
            <AgentAvatarImg src={avatarSrc} />
            <input
              ref={fileInputRef}
              type="file"
              accept="image/*"
              className="hidden"
              onChange={onPickAvatar}
              disabled={!isOwner}
            />
          </button>
          <div className="flex-1 space-y-2">
            <Label htmlFor="agent-profile-name">{tr("Name", "名称")}</Label>
            <Input
              id="agent-profile-name"
              value={name}
              onChange={(e) => {
                setName(e.target.value);
                setError(null);
              }}
              placeholder={tr("My helper", "我的助手")}
              disabled={!isOwner}
            />
            <div className="flex items-center gap-1.5 text-xs text-muted-foreground">
              <span>ID:</span>
              <code className="rounded bg-muted px-1.5 py-0.5 font-mono text-[11px]">
                {agent.id}
              </code>
              <button
                type="button"
                onClick={async () => {
                  try {
                    await navigator.clipboard.writeText(agent.id);
                    setIdCopied(true);
                    if (idCopyTimerRef.current) clearTimeout(idCopyTimerRef.current);
                    idCopyTimerRef.current = setTimeout(() => setIdCopied(false), 2000);
                  } catch {
                    // clipboard blocked
                  }
                }}
                title={idCopied ? tr("Copied", "已复制") : tr("Copy Agent ID", "复制 Agent ID")}
                aria-label={tr("Copy Agent ID", "复制 Agent ID")}
                className="inline-flex size-5 items-center justify-center rounded text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
              >
                {idCopied ? (
                  <Check className="size-3.5 text-emerald-600 dark:text-emerald-400" />
                ) : (
                  <Copy className="size-3.5" />
                )}
              </button>
            </div>
          </div>
        </div>

        <div className="space-y-2">
          <Label htmlFor="agent-profile-desc">{tr("Description", "描述")}</Label>
          <Textarea
            id="agent-profile-desc"
            value={description}
            onChange={(e) => setDescription(e.target.value)}
            placeholder={tr("What is this agent for?", "这个 Agent 有什么用途？")}
            rows={3}
            disabled={!isOwner}
          />
        </div>
      </div>

      <div className="space-y-3 rounded-lg border border-border bg-card p-5">
        <div className="flex items-start justify-between gap-4">
          <div className="space-y-1">
            <Label htmlFor="agent-profile-public" className="text-sm font-medium">
              {tr("Public access", "公开访问")}
            </Label>
            <p className="text-xs text-muted-foreground">
              {isPublic
                ? tr("Anyone with the link can chat. Their history stays private to them.", "任何获得链接的人都可以聊天，聊天记录仅对其本人可见。")
                : tr("Only you can use this agent.", "只有你可以使用这个 Agent。")}
            </p>
          </div>
          <Switch
            id="agent-profile-public"
            checked={isPublic}
            onCheckedChange={(v) => {
              setIsPublic(!!v);
              setLinkCopied(false);
            }}
            disabled={!isOwner}
          />
        </div>
        {isPublic && agent && (
          <div className="flex gap-2">
            <Input
              readOnly
              value={
                typeof window !== "undefined"
                  ? `${window.location.origin}/agents/${agent.id}/chat/`
                  : `/agents/${agent.id}/chat/`
              }
              onFocus={(e) => e.currentTarget.select()}
              className="font-mono text-xs"
            />
            <Button
              type="button"
              variant="outline"
              onClick={async () => {
                if (!agent) return;
                const url = `${window.location.origin}/agents/${agent.id}/chat/`;
                try {
                  await navigator.clipboard.writeText(url);
                  setLinkCopied(true);
                  setTimeout(() => setLinkCopied(false), 2000);
                } catch {
                  // clipboard blocked — user can still select the input
                }
              }}
            >
              {linkCopied ? (
                <>
                  <Check className="h-4 w-4 mr-1.5" />
                  {tr("Copied", "已复制")}
                </>
              ) : (
                <>
                  <Copy className="h-4 w-4 mr-1.5" />
                  {tr("Copy", "复制")}
                </>
              )}
            </Button>
          </div>
        )}
      </div>
    </div>
  );
}

// AgentAvatarImg renders the avatar with a Bot fallback so an agent
// without an uploaded avatar.png doesn't show a broken-image icon.
// Mirrors the team-switcher's AgentAvatar but takes a plain src so we
// can swap in the local blob URL during edit.
function AgentAvatarImg({ src }: { src: string }) {
  const [failed, setFailed] = React.useState(false);
  React.useEffect(() => {
    setFailed(false);
  }, [src]);
  if (failed) {
    return (
      <div className="flex h-full w-full items-center justify-center bg-primary/10 dark:bg-primary/15">
        <Bot className="h-9 w-9 text-primary" />
      </div>
    );
  }
  return (
    // eslint-disable-next-line @next/next/no-img-element
    <img
      src={src}
      alt=""
      className="h-full w-full object-cover"
      onError={() => setFailed(true)}
    />
  );
}
