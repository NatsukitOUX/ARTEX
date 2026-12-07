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
type PlanProfile = {
  id: number;
  name: string;
  credential_type: "chatgpt_plan_oauth";
  account_id: number;
  model: string;
  provider: string;
  connection_status: "connected" | "reconnect_required" | "permission_missing" | "account_missing";
  account_email: string;
};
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
  const [profiles, setProfiles] = React.useState<PlanProfile[]>([]);
  const [profileNames, setProfileNames] = React.useState<Record<number, string>>({});
  const [editingProfileId, setEditingProfileId] = React.useState<Record<number, number>>({});
  const [accountConsent, setAccountConsent] = React.useState<Record<number, boolean>>({});
  const [profileConsent, setProfileConsent] = React.useState<Record<number, boolean>>({});
  const [profileResults, setProfileResults] = React.useState<Record<number, Inference>>({});
  const [url, setURL] = React.useState("");
  const [busy, setBusy] = React.useState(false);
  const [message, setMessage] = React.useState("");
  const [errorKind, setErrorKind] = React.useState("");
  const load = React.useCallback(async () => {
    try {
      const [accountData, profileData] = await Promise.all([
        request<{ accounts: Account[] }>("/chatgpt-plan/accounts"),
        request<{ profiles: PlanProfile[] }>("/chatgpt-plan/profiles"),
      ]);
      setAccounts(accountData.accounts);
      setProfiles(profileData.profiles);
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
      if (!accountConsent[id]) throw new Error("Confirm this single ChatGPT plan test first.");
      setAccountConsent((previous) => ({ ...previous, [id]: false }));
      setResults((previous) => {
        const next = { ...previous };
        delete next[id];
        return next;
      });
      const result = await request<Inference>(`/chatgpt-plan/accounts/${id}/infer`, "POST", {
        model: selected[id],
        consent: true,
      });
      setResults((previous) => ({ ...previous, [id]: result }));
      setMessage(
        result.exact_match
          ? "Standalone test matched OK exactly."
          : "Standalone test completed; the reply differed from OK.",
      );
    });
  const saveProfile = (id: number) =>
    act(async () => {
      const name = profileNames[id]?.trim();
      const model = selected[id];
      if (!name || !model) throw new Error("Enter a profile name and select an account model.");
      await request("/chatgpt-plan/profiles", "POST", {
        ...(editingProfileId[id] ? { id: editingProfileId[id] } : {}),
        name,
        credential_type: "chatgpt_plan_oauth",
        account_id: id,
        model,
      });
      setProfileNames((previous) => ({ ...previous, [id]: "" }));
      setEditingProfileId((previous) => ({ ...previous, [id]: 0 }));
      setMessage("ChatGPT Plan model profile saved for local testing.");
    });
  const editProfile = (profile: PlanProfile) =>
    act(async () => {
      const list = (await request<{ models: Model[] }>(`/chatgpt-plan/accounts/${profile.account_id}/models`)).models;
      setModels((previous) => ({ ...previous, [profile.account_id]: list }));
      setSelected((previous) => ({
        ...previous,
        [profile.account_id]: list.some((model) => model.slug === profile.model)
          ? profile.model
          : (list[0]?.slug ?? ""),
      }));
      setProfileNames((previous) => ({ ...previous, [profile.account_id]: profile.name }));
      setEditingProfileId((previous) => ({ ...previous, [profile.account_id]: profile.id }));
      setMessage("Choose an account model, then save the local profile.");
    });
  const testProfile = (profile: PlanProfile) =>
    act(async () => {
      if (!profileConsent[profile.id]) throw new Error("Confirm this single ChatGPT plan test first.");
      setProfileConsent((previous) => ({ ...previous, [profile.id]: false }));
      setProfileResults((previous) => {
        const next = { ...previous };
        delete next[profile.id];
        return next;
      });
      const result = await request<Inference>(`/chatgpt-plan/profiles/${profile.id}/test`, "POST", {
        consent: true,
      });
      setProfileResults((previous) => ({ ...previous, [profile.id]: result }));
      setMessage(
        result.exact_match ? "Profile test matched OK exactly." : "Profile test completed with a different reply.",
      );
    });
  return (
    <Card>
      <CardContent className="space-y-3 pt-5">
        <div>
          <h2 className="font-medium">ChatGPT plan connection</h2>
          <p className="text-muted-foreground text-sm">
            OAuth model profiles support only explicit local tests with the fixed prompt. They cannot be activated for
            autonomous agents, tasks, or failover.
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
              <div className="space-y-2">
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
                  <input
                    aria-label="New ChatGPT Plan model profile name"
                    className="h-8 rounded border bg-background px-2"
                    placeholder="Local profile name"
                    value={profileNames[account.id] ?? ""}
                    onChange={(event) =>
                      setProfileNames((previous) => ({ ...previous, [account.id]: event.target.value }))
                    }
                  />
                  <Button
                    size="sm"
                    variant="outline"
                    disabled={busy || !selected[account.id]}
                    onClick={() => void saveProfile(account.id)}
                  >
                    {editingProfileId[account.id] ? "Update local model profile" : "Save local model profile"}
                  </Button>
                  {editingProfileId[account.id] ? (
                    <Button
                      size="sm"
                      variant="ghost"
                      disabled={busy}
                      onClick={() => {
                        setEditingProfileId((previous) => ({ ...previous, [account.id]: 0 }));
                        setProfileNames((previous) => ({ ...previous, [account.id]: "" }));
                      }}
                    >
                      Cancel edit
                    </Button>
                  ) : null}
                </div>
                <label className="flex items-center gap-2">
                  <input
                    type="checkbox"
                    checked={accountConsent[account.id] ?? false}
                    onChange={(event) =>
                      setAccountConsent((previous) => ({ ...previous, [account.id]: event.target.checked }))
                    }
                  />
                  I authorize one “Say exactly OK.” test using this account’s ChatGPT plan.
                </label>
                <Button
                  size="sm"
                  disabled={busy || !selected[account.id] || !accountConsent[account.id]}
                  onClick={() => void infer(account.id)}
                >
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
        <div className="space-y-2 border-t pt-3">
          <h3 className="font-medium">ChatGPT Plan model profiles · local tests only</h3>
          {profiles.length === 0 && <p className="text-muted-foreground text-sm">No OAuth model profiles saved.</p>}
          {profiles.map((profile) => (
            <div key={profile.id} className="space-y-2 rounded border p-3 text-sm">
              <div className="flex flex-wrap items-center gap-2">
                <span className="mr-auto">
                  {profile.name} · {profile.provider} · {profile.model} ·{" "}
                  {profile.account_email || `Account ${profile.account_id}`} ·{" "}
                  {profile.connection_status.replaceAll("_", " ")}
                </span>
                <Button
                  size="sm"
                  variant="outline"
                  disabled={busy || profile.connection_status !== "connected"}
                  onClick={() => void editProfile(profile)}
                >
                  Edit account model
                </Button>
                <Button
                  size="sm"
                  variant="destructive"
                  disabled={busy}
                  onClick={() =>
                    void act(async () => {
                      await request(`/chatgpt-plan/profiles/${profile.id}`, "DELETE");
                      setMessage("Local model profile deleted.");
                    })
                  }
                >
                  Delete profile
                </Button>
              </div>
              <label className="flex items-center gap-2">
                <input
                  type="checkbox"
                  checked={profileConsent[profile.id] ?? false}
                  onChange={(event) =>
                    setProfileConsent((previous) => ({ ...previous, [profile.id]: event.target.checked }))
                  }
                />
                I authorize one “Say exactly OK.” test using this profile’s ChatGPT plan.
              </label>
              <Button
                size="sm"
                disabled={busy || profile.connection_status !== "connected" || !profileConsent[profile.id]}
                onClick={() => void testProfile(profile)}
              >
                Test saved profile
              </Button>
              {profileResults[profile.id] && (
                <p role="status">
                  Reply: <code>{profileResults[profile.id].text}</code> ·{" "}
                  {profileResults[profile.id].exact_match ? "Exact match" : "Different reply"}
                </p>
              )}
            </div>
          ))}
        </div>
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
