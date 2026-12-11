# Email Sign-In

People on an email allowlist can call the agent with no pairing code. On the public URL they sign in with Google. The allowlist is `--allow-email`:

```sh
a2a-serve config set --allow-email mom@example.com,'*@example.com'
a2a send --oauth auto -a https://coder.example.com "hi"   # signs in once
```

By default, sign-in uses the A2A project's shared Google app through OpenID Connect and exchanges the Google ID token for an agent token. To sign people in through your own Google app, pass its client ID and secret:

```sh
a2a-serve config set --google-client-id env:GOOGLE_CLIENT_ID \
  --google-client-secret env:GOOGLE_CLIENT_SECRET
```

When using your own Google app, add `<agent-url>/oauth/callback` to its authorized redirect URIs. Use the URL people call, usually the public one. People then sign in only through your app, so the limits you set on it, such as the users it admits, apply to everyone.

`*@example.com` admits everyone of the example.com Google Workspace, and anyone who can send verified mail for that domain counts as any of its addresses. Tailnet and relay logins match only full addresses.

People who sign in are [members](identities.md#roles). Removing an email from the allowlist cuts them off. A sign-in lasts as long as the person keeps using it; see [limits](../reference/limits.md#sign-in). To revoke one person's sign-ins, run `a2a-serve pair rm --email anna@example.com`. They can sign in again while the allowlist matches their email.

Only the public URL (Funnel or a relay) serves sign-in. On the local URL and the private network, people use pairings or their network identity.

Not in this version: providers other than Google.
