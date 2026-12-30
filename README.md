# smtp2graph

A lightweight proxy that provides an SMTP endpoint and relays emails to Microsoft 365 via the Microsoft Graph API. Easily integrate legacy systems or scripts with modern Microsoft mail services.

## Features

- Simple SMTP server interface
- Relays mail to Microsoft 365 using Graph API
- Sentry error reporting (optional)

## Quick Start

To get started with smtp2graph:

1. Register a Microsoft Entra (Azure AD) application.
2. Set required environment variables.
3. Run the application using Docker.
4. Send mail via SMTP.

See the sections below for detailed instructions.

### Registering a Microsoft Entra App

To allow smtp2graph to relay emails via Microsoft 365, you must register an application in Microsoft Entra (Azure AD):

1. **Go to the Azure Portal:**
   - Visit https://portal.azure.com and sign in with an account that has permission to register applications.
2. **Register a new application:**
   - Navigate to **Azure Active Directory** > **App registrations** > **New registration**.
   - Enter a name (e.g., `smtp2graph`).
   - Set the supported account type (usually "Accounts in this organizational directory only").
   - Redirect URI is not required for client credentials flow.
   - Click **Register**.
3. **Configure API permissions:**
   - In your app registration, go to **API permissions** > **Add a permission** > **Microsoft Graph** > **Application permissions**.
   - Search for and add `Mail.Send`.
   - Click **Grant admin consent** for your tenant (requires admin privileges).
4. **Create a client secret:**
   - Go to **Certificates & secrets** > **New client secret**.
   - Add a description and choose an expiry period.
   - Click **Add** and copy the generated value. This is your `CLIENT_SECRET`.
5. **Collect required IDs:**
   - **CLIENT_ID:** Found on the app registration's **Overview** page as "Application (client) ID".
   - **TENANT_ID:** Found on the same page as "Directory (tenant) ID".
   - **CLIENT_SECRET:** The value you copied above.

**Note:**

- The app must have `Mail.Send` application permission (not delegated).
- Admin consent is required for application permissions.

### Environment variables

   - `ENTRA_CLIENT_ID` (Microsoft Entra App registration client ID, required)
   - `ENTRA_TENANT_ID` (Microsoft Entra Directory/tenant ID, required)
   - `ENTRA_CLIENT_SECRET` (Microsoft Entra App registration client secret, required)
   - `SENDER_EMAIL` (Email address used as sender, required)
   - `SENDER_PASSWORD` (Local SMTP relay password, required)
   - `SMTP_SERVER_ADDR` (SMTP listen address, default: `:1025`)
   - `SMTP_SERVER_DOMAIN` (SMTP server domain, default: `localhost`)
   - `SMTP_MAX_MESSAGE_BYTES` (Maximum allowed message size in bytes, default and maximum: `2900000`; keeps the base64-encoded MIME request within Microsoft Graph's 4 MB write limit)
   - `SMTP_MAX_RECIPIENTS` (Maximum allowed recipients per message, default: `50`)
   - `SMTP_WRITE_TIMEOUT` (Write timeout for SMTP connections, default: `10s`)
   - `SMTP_READ_TIMEOUT` (Read timeout for SMTP connections, default: `10s`)
   - `SENTRY_DSN` (Sentry DSN for error reporting, optional)

### Running with Docker

The recommended way to run smtp2graph is via Docker. You can use the published image from GitHub Container Registry:

```sh
docker run --rm \
  -e ENTRA_CLIENT_ID=... \
  -e ENTRA_TENANT_ID=... \
  -e ENTRA_CLIENT_SECRET=... \
  -e SENDER_EMAIL=... \
  -e SENDER_PASSWORD=... \
  -e SMTP_SERVER_ADDR=:1025 \
  -p 127.0.0.1:1025:1025 \
  ghcr.io/oamn/smtp2graph:latest
```

**Security Recommendation:**

For production deployments, it is strongly recommended to use implicit SSL/TLS (SMTPS, typically port 465) for all SMTP connections. You should use a TLS reverse proxy in front of smtp2graph to provide secure SMTP connections.

Set any additional environment variables as needed. Adjust port mapping if you change `SMTP_SERVER_ADDR`.

### Usage Example

Send an email using any SMTP client (e.g., `swaks`, `ncat`, or a script):

```sh
swaks --to user@example.com --from sender@example.com --server localhost:1025 --auth
```

## Delivery and operations

- Authenticate using AUTH PLAIN with `SENDER_EMAIL` and `SENDER_PASSWORD`. The listener has no TLS support. Keep the connection private or terminate TLS at a trusted proxy.
- Only accepted SMTP envelope recipients can receive mail. Matching addresses in To and Cc stay visible, with To taking precedence. The relay removes extra and resent recipients, merges repeated fields, and places remaining recipients in Bcc. Address matching is exact. A malformed address list loses visibility. Plain-text fallback hides all recipients.
- SMTP 250 after DATA means Graph accepted the request. Final delivery may still fail. The relay has no queue and never retries a submission itself. A timeout can leave the outcome unknown, so a client retry can duplicate a message.
- Confirmed invalid recipients return 550 and excessive size returns 552. Invalid message format detected locally or by Graph returns `554 5.6.0`. Other upstream errors return 451. Graph throttling (429) returns 451 for that submission and logs a valid Retry-After deadline. Clients should back off before retrying. Independent submissions still reach Graph.
- Structured submission logs include a process-local ID, input bytes, envelope count, elapsed time, active submissions and status codes. Check repeated 401 or 403 responses against Entra credentials and permissions. Shutdown logs show drain duration. Message content and addresses are excluded from submission logs.

## Local Development

Use the Go version in `go.mod` or activate mise with `.tool-versions`. Tests use local SMTP and mocked Graph responses. Only a live relay needs Entra credentials.

Clone this repository and set the required environment variables. You can then build and run the application directly:

```sh
go build -o smtp2graph .
./smtp2graph
```

To check the current version and build info:

```sh
./smtp2graph --version
```

To run all tests:

```sh
go mod tidy -diff
go vet ./...
go tool staticcheck ./...
go tool govulncheck ./...
go test -race -cover ./...
```

### Container smoke tests

The runtime uses `scratch` with a static binary, the Go builder's CA bundle and UID/GID `65532:65532`. It has no shell or package manager.

CI tests Linux amd64 and arm64 on pull requests and before publishing from main. To test locally with Docker Buildx, Bash and OpenSSL, choose a supported architecture (cross-architecture execution requires emulation).

```sh
arch=amd64
docker buildx build --platform "linux/$arch" --load -t "smtp2graph:$arch" .
bash .github/smoke/run.sh "$arch"
```

The smoke test checks the bundled CA certificates and runs the relay read-only on an internal Docker network. A Python test container simulates Entra and Graph over HTTPS and submits mail through SMTP. No tenant credentials or external mail delivery are involved.

### Dependency maintenance

Dependabot checks Go modules including govulncheck. The weekly refresh workflow proposes draft PRs for Go patches within the current minor release and the Go builder image digest. Enable GitHub Actions PR creation in repository settings. Check CI before merging automated updates.

## License

MIT License. See `LICENSE` file.
