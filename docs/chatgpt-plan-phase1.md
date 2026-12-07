# ChatGPT plan connection: Phase 1

ARTEX supports OpenAI's documented [Sign in with ChatGPT flow for open-source clients](https://developers.openai.com/siwc/token-sharing-open-source/sign-in). The connection card is in **System → LLM**. This phase connects an account, verifies the grant, manages the renewable session, and sends one fixed harmless prompt to the public Responses API. It does not appear in LLM profiles, the failover pool, task or agent selectors, or autonomous testing agents. Existing API-key providers work as before.

## Local Docker or Podman setup

1. Run the checkout with `docker compose up -d --build` or the corresponding `podman compose` command. The source Compose file publishes ARTEX on `127.0.0.1:8787` by default.
2. Open ARTEX from the same machine at `http://127.0.0.1:8787` and sign in to ARTEX.
3. In **System → LLM**, choose **Add ChatGPT account**, then **Open ChatGPT authorization**. Approve both identity and ChatGPT plan usage in the system browser.
4. Return to ARTEX, choose **Refresh list**, and use **Test fixed prompt** if desired. A successful test confirms that the grant can make a Responses request for that model at that time. A valid identity alone is insufficient; the `chatgpt.tokens.use.direct` and `resource.invoke` permissions are required.

The callback URI is `http://127.0.0.1:8787/auth/callback`. To change the host-published port, set `ARTEX_CHATGPT_CALLBACK_PORT` in `.env` and recreate the ARTEX container. For example, port `9877` publishes `127.0.0.1:9877:8787`, and ARTEX sends `http://127.0.0.1:9877/auth/callback` in both authorization and token exchange. Keep the scheme, host, and `/auth/callback` path unchanged. `localhost` is not accepted. The callback must reach the machine running the browser; opening a remote ARTEX URL without a local tunnel cannot complete this loopback flow.

The authorization attempt lives in server memory for five minutes and is single use. Restarting ARTEX before the callback requires a new attempt. A later sign-in to an existing account reuses its issued client ID and this installation's stable host ID. **Reconnect** repeats authorization for that registration. **Disconnect** revokes its refresh token and removes local tokens. If ARTEX cannot confirm remote revocation, it still removes local credentials and reports that fact; the user can also disconnect ARTEX in ChatGPT Settings.

The account's issued client ID, verified subject, granted scopes, and token expiry are stored in a dedicated PostgreSQL record. Access, refresh, and retained ID tokens are encrypted with ARTEX's existing AES-256-GCM secret key, which must be backed up with `keys/secret.key` (or supplied as `ARTEX_SECRET_KEY`). The credentials are never sent to the browser or exposed through the LLM profile API. Key rotation includes these token columns. ARTEX's authenticated API routes guard connection management; the public callback validates its loopback Host, random state, one-time attempt, issued client ID, ID-token signature, issuer, audience, expiry, nonce, and account subject. Token exchanges use the published OpenAI endpoints and refuse redirects.

The standalone test posts `Reply with the single word OK.` with `store:false`, `stream:true`, no tools, and a small output cap. It requires a completed stream event. ARTEX does not save the response in an agent transcript.

## Remaining work

Phase 2 may connect this credential to an explicitly selected, user-authorized interactive provider, with model discovery, usage and rate-limit UX, policy review for background use, and safeguards for task orchestration. Phase 1 deliberately has no autonomous-agent wiring. Live OpenAI account consent and entitlement have not been tested by the mock-server suite; an eligible account and OpenAI availability are needed for that manual end-to-end check.
