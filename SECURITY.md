# Security Policy

## Reporting a vulnerability

Please do not open a public issue for a suspected vulnerability. Use GitHub Private Vulnerability Reporting for this repository (**Security** tab -> **Report a vulnerability**) if it is enabled. If that option is unavailable, contact the repository owner privately through GitHub and share only the minimum details needed to reproduce the issue.

Include, where possible:

- the affected file, service or commit;
- the impact and the conditions needed to trigger it;
- safe reproduction steps (do not include real secrets, tokens or personal data);
- a suggested fix or mitigation, if you have one.

## Supported versions

This is a personal, self-hosted home-cloud project. Only the latest `main` branch is supported with security fixes. Older commits, forks and local modifications are not supported.

## Secrets and credentials

- Never commit `.env` files, `.env.*` variants (except documented examples such as `.env.example`), private keys, certificates, tokens or passwords.
- Rotate any credential immediately if it may have been committed, shared or exposed in logs or screenshots; removing it from the latest commit is not enough.
- Keep real values only in local, untracked environment files or a secrets manager, and commit placeholders only.

## Network exposure

- Services are intended to be reachable only on a trusted LAN or through Tailscale, not directly from the public internet.
- Bind published ports to a specific trusted interface where supported. For Sunshine, set `SUNSHINE_BIND_ADDRESS` to the LAN or Tailscale address instead of exposing the ports on all interfaces.
- Do not port-forward administrative interfaces (for example Portainer, dashboards or Sunshine's web UI) from the router.

## Dependencies

GitHub Actions and Docker image references are monitored with Dependabot (`.github/dependabot.yml`). Review dependency updates before merging, especially major-version or image-tag changes.

## Disclosure

Please allow a reasonable time for a fix to be prepared and merged before public disclosure. Credit will be given to reporters who wish to be named.
