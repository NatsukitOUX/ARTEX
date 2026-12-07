"use client";

import * as React from "react";

import { Button } from "@/components/ui/button";
import { Card, CardContent } from "@/components/ui/card";
import { apiFetch, errorMessage } from "@/lib/api-fetch";

type Account = { id: number; client_id: string; email: string; plan_enabled: boolean; expires_at: string };
async function request<T>(path: string, method = "GET", body?: object): Promise<T> {
  const res = await apiFetch(path, {
    method,
    headers: body ? { "Content-Type": "application/json" } : undefined,
    body: body ? JSON.stringify(body) : undefined,
  });
  if (!res.ok) throw new Error(await errorMessage(res, `HTTP ${res.status}`));
  return (await res.json()) as T;
}

// OAuth lives alongside API-key profiles, but is deliberately absent from the
// agent profile editor and failover picker during Phase 1.
export function ChatGPTPlanCard() {
  const [accounts, setAccounts] = React.useState<Account[]>([]);
  const [url, setURL] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [message, setMessage] = React.useState("");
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
    try {
      await task();
      await load();
    } catch (e) {
      setMessage((e as Error).message);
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
  return (
    <Card>
      <CardContent className="space-y-3 pt-5">
        <div>
          <h2 className="font-medium">ChatGPT plan connection</h2>
          <p className="text-muted-foreground text-sm">
            Phase 1: account connection and a fixed standalone test only. This account cannot be selected by autonomous
            agents.
          </p>
        </div>
        <div className="flex flex-wrap gap-2">
          <Button variant="outline" disabled={busy} onClick={() => void start()}>
            Add ChatGPT account
          </Button>
          <Button variant="ghost" disabled={busy} onClick={() => void load()}>
            Refresh list
          </Button>
          {url && (
            <Button asChild>
              <a href={url} target="_blank" rel="noopener noreferrer">
                Open ChatGPT authorization
              </a>
            </Button>
          )}
        </div>
        {accounts.map((a) => (
          <div key={a.id} className="flex flex-wrap items-center gap-2 rounded border p-3 text-sm">
            <div className="mr-auto">
              <div>{a.email ? `${a.email} · ${a.client_id}` : a.client_id}</div>
              <div className="text-muted-foreground">
                {a.plan_enabled ? "Plan permission granted" : "Plan permission missing"} · Expires{" "}
                {new Date(a.expires_at).toLocaleString()}
              </div>
            </div>
            <Button size="sm" variant="outline" disabled={busy} onClick={() => void start(a.id)}>
              Reconnect
            </Button>
            <Button
              size="sm"
              variant="outline"
              disabled={busy}
              onClick={() =>
                void act(async () => {
                  await request(`/chatgpt-plan/accounts/${a.id}/refresh`, "POST");
                  setMessage("Session refreshed.");
                })
              }
            >
              Refresh token
            </Button>
            <Button
              size="sm"
              variant="outline"
              disabled={busy || !a.plan_enabled}
              onClick={() =>
                void act(async () => {
                  await request(`/chatgpt-plan/accounts/${a.id}/probe`, "POST");
                  setMessage("Standalone test succeeded.");
                })
              }
            >
              Test fixed prompt
            </Button>
            <Button
              size="sm"
              variant="destructive"
              disabled={busy}
              onClick={() =>
                void act(async () => {
                  const result = await request<{ remote_revocation_confirmed: boolean }>(
                    `/chatgpt-plan/accounts/${a.id}`,
                    "DELETE",
                  );
                  setMessage(
                    result.remote_revocation_confirmed
                      ? "Disconnected."
                      : "Local credentials removed. Remote revocation was not confirmed; disconnect ARTEX in ChatGPT Settings.",
                  );
                })
              }
            >
              Disconnect
            </Button>
          </div>
        ))}
        {message && (
          <p className="text-sm" role="status">
            {message}
          </p>
        )}
      </CardContent>
    </Card>
  );
}
