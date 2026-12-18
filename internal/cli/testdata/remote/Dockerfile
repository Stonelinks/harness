# A bare remote for `mise run check-remote`: sshd, curl and an unprivileged
# account, which is all `harness remote setup` asks of a machine.
FROM debian:13-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl openssh-server \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --create-home --shell /bin/bash dev \
    && useradd --create-home --shell /bin/bash dev2 \
    && mkdir -p /run/sshd

EXPOSE 22
# The test mounts its throwaway public key at /keys/authorized_keys, owned by
# the host's user, so sshd must not insist on the account owning it.
CMD ["/usr/sbin/sshd", "-D", "-e", "-o", "StrictModes=no", "-o", "PasswordAuthentication=no", "-o", "AuthorizedKeysFile=/keys/authorized_keys"]
