# Security Policy

## Supported Versions

Security fixes are applied to the latest `main` branch and the most recent tagged release.

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for security vulnerabilities.

Instead, report vulnerabilities privately via GitHub's **Private Vulnerability Reporting** (Security Advisories) tab on this repository, or contact the maintainer directly via the contact page at https://tohfaakib.com/.

Include:
- A clear description of the vulnerability and potential impact.
- Steps to reproduce or a minimal proof of concept.
- Any suggested remediation.

We aim to acknowledge reports within 72 hours.

## Deployment Security Recommendations

- **Do not expose HAProxy or the control API directly to the public internet without authentication and network restrictions.**
- Keep `API_BIND_ADDR=127.0.0.1` and `haproxy_bind_addr="127.0.0.1:41234"` unless you explicitly restrict access with a firewall, Tailscale/WireGuard VPN, and strong credentials.
- Always set a strong random `API_SECRET_KEY` (e.g., `openssl rand -hex 32`).
- Configure `proxy_users` in `config.json` whenever HAProxy binds to a non-loopback interface so 3proxy enforces `auth strong`.
- Keep `config.json` and `.env` readable only by `root` (`chmod 600`).
