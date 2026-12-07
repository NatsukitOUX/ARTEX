"use client";

import * as React from "react";

import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { apiFetch } from "@/lib/api-fetch";

type Account = {
  id: number;
  client_id: string;
  email: string;
  connected: boolean;
  identity_verified: boolean;
  plan_enabled: boolean;
  expires_at: string;
};
type Model = { slug: string; display_name: string };
type Inference = { model: string; text: string; exact_match: boolean; request_id?: string };
class PlanRequestError extends Error {
  kind: string;
  constructor(message: string, kind: string) {
    super(message);
    this.kind = kind;
  }
}
async function request<T>(path: string, method = "GET", body?: object): Promise<T> {
  const res = await apiFetch(path, {
    method,
    headers: body ? { "Content-Type": "application/json" } : undefined,
    body: body ? JSON.stringify(body) : undefined,
  });
  const payload = (await res.json()) as T & { error?: string; kind?: string; code?: string; request_id?: string };
  if (!res.ok) {
    const detail = [payload.code, payload.request_id].filter(Boolean).join(" · ");
    throw new PlanRequestError(
      `${payload.error || `HTTP ${res.status}`}${detail ? ` (${detail})` : ""}`,
      payload.kind || "",
    );
  }
  return payload;
}

// This card remains separate from the API-key provider editor and agent pool.
export function ChatGPTPlanCard() {
  const [accounts, setAccounts] = React.useState<Account[]>([]);
  const [models, setModels] = React.useState<Record<number, Model[]>>({});
  const [selected, setSelected] = React.useState<Record<number, string>>({});
  const [results, setResults] = React.useState<Record<number, Inference>>({});
  const [url, setURL] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [message, setMessage] = React.useState("");
  const [errorKind, setErrorKind] = React.useState("");
  const load = React.useCallback(async () => {
    try {
      setAccounts((await request<{ accounts: Account[] }>("/chatgpt-plan/accounts")).accounts);
    } catch (e) {
      setMessage((e as Error).message);
    }
  }, []);
  React.useEffect(() => {
    void load();
  }, [load]);
  async function act(task: () => Promise<void>) {
    setBusy(true);
    setMessage("");
    setErrorKind("");
    try {
      await task();
      await load();
    } catch (e) {
      setMessage((e as Error).message);
      setErrorKind(e instanceof PlanRequestError ? e.kind : "");
    } finally {
      setBusy(false);
    }
  }
  const start = (id = 0) =>
    act(async () => {
      const result = await request<{ authorization_url: string }>("/chatgpt-plan/start", "POST", { credential_id: id });
      setURL(result.authorization_url);
      setMessage("Open the authorization link, then return here and refresh the account list.");
    });
  const loadModels = (id: number) =>
    act(async () => {
      const list = (await request<{ models: Model[] }>(`/chatgpt-plan/accounts/${id}/models`)).models;
      setModels((previous) => ({ ...previous, [id]: list }));
      setSelected((previous) => ({
        ...previous,
        [id]: list.some((model) => model.slug === previous[id]) ? previous[id] : (list[0]?.slug ?? ""),
      }));
      setMessage(
        list.length ? `${list.length} account models loaded.` : "No listed models are available for this account.",
      );
    });
  const infer = (id: number) =>
    act(async () => {
      setResults((previous) => {
        const next = { ...previous };
        delete next[id];
        return next;
      });
      const result = await request<Inference>(`/chatgpt-plan/accounts/${id}/infer`, "POST", { model: selected[id] });
      setResults((previous) => ({ ...previous, [id]: result }));
      setMessage(
        result.exact_match
          ? "Standalone test matched OK exactly."
          : "Standalone test completed; the reply differed from OK.",
      );
    });
  return (
    <Card>
      <CardContent className="space-y-3 pt-5">
        <div>
          <h2 className="font-medium">ChatGPT plan connection</h2>
          <p className="text-muted-foreground text-sm">
            Account models and a fixed standalone Responses test. This connection is not available to autonomous agents.
          </p>
        </div>
        <div className="flex flex-wrap gap-2">
          <Button variant="outline" disabled={busy} onClick={() => void start()}>
            Add ChatGPT account
          </Button>
          <Button variant="ghost" disabled={busy} onClick={() => void load()}>
            Refresh accounts
          </Button>
          {url && (
            <Button asChild>
              <a href={url} target="_blank" rel="noopener noreferrer">
                Open ChatGPT authorization
              </a>
            </Button>
          )}
        </div>
        {accounts.map((account) => (
          <div key={account.id} className="space-y-3 rounded border p-3 text-sm">
            <div className="flex flex-wrap items-center gap-2">
              <div className="mr-auto">
                <div>{account.email ? `${account.email} · ${account.client_id}` : account.client_id}</div>
                <div className="text-muted-foreground">
                  {account.identity_verified ? "Identity verified" : "Identity needs verification"} ·{" "}
                  {account.plan_enabled ? "Plan permission granted" : "Reconnect to enable plan usage"} · Token expires{" "}
                  {new Date(account.expires_at).toLocaleString()}
                </div>
              </div>
              <Button size="sm" variant="outline" disabled={busy} onClick={() => void start(account.id)}>
                Reconnect
              </Button>
              <Button
                size="sm"
                variant="outline"
                disabled={busy || !account.plan_enabled}
                onClick={() =>
                  void act(async () => {
                    await request(`/chatgpt-plan/accounts/${account.id}/refresh`, "POST");
                    setMessage("Session refreshed.");
                  })
                }
              >
                Refresh token
              </Button>
              <Button
                size="sm"
                variant="outline"
                disabled={busy || !account.plan_enabled}
                onClick={() => void loadModels(account.id)}
              >
                Refresh models
              </Button>
              <Button
                size="sm"
                variant="destructive"
                disabled={busy}
                onClick={() =>
                  void act(async () => {
                    const result = await request<{ remote_revocation_confirmed: boolean }>(
                      `/chatgpt-plan/accounts/${account.id}`,
                      "DELETE",
                    );
                    setMessage(
                      result.remote_revocation_confirmed
                        ? "Disconnected."
                        : "Local credentials removed. Remote revocation was not confirmed; disconnect ARTEX in ChatGPT Settings.",
                    );
                    setModels((previous) => {
                      const next = { ...previous };
                      delete next[account.id];
                      return next;
                    });
                    setResults((previous) => {
                      const next = { ...previous };
                      delete next[account.id];
                      return next;
                    });
                  })
                }
              >
                Disconnect
              </Button>
            </div>
            {models[account.id] && (
              <div className="flex flex-wrap items-center gap-2">
                <label htmlFor={`chatgpt-model-${account.id}`}>Model</label>
                <select
                  id={`chatgpt-model-${account.id}`}
                  className="h-8 min-w-48 rounded border bg-background px-2"
                  value={selected[account.id] ?? ""}
                  onChange={(event) => setSelected((previous) => ({ ...previous, [account.id]: event.target.value }))}
                >
                  {models[account.id].map((model) => (
                    <option key={model.slug} value={model.slug}>
                      {model.display_name}
                    </option>
                  ))}
                </select>
                <Button size="sm" disabled={busy || !selected[account.id]} onClick={() => void infer(account.id)}>
                  Test “Say exactly OK.”
                </Button>
              </div>
            )}
            {results[account.id] && (
              <p role="status">
                Reply: <code>{results[account.id].text}</code> ·{" "}
                {results[account.id].exact_match ? "Exact match" : "Different reply"}
              </p>
            )}
          </div>
        ))}
        {message && (
          <p className="text-sm" role="status">
            {message}
          </p>
        )}
        {errorKind === "quota_exhausted" && (
          <a
            className="text-sm underline"
            href="https://chatgpt.com/settings/usage"
            target="_blank"
            rel="noopener noreferrer"
          >
            Review ChatGPT usage and app limits
          </a>
        )}
      </CardContent>
    </Card>
  );
}
