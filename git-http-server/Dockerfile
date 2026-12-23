FROM golang:1.24-bookworm AS engine-build
WORKDIR /src
COPY engine/ ./
RUN CGO_ENABLED=0 go build -trimpath -o /out/toyengine ./cmd/toyengine

FROM debian:trixie-slim

RUN apt-get update && \
    apt-get install -y --no-install-recommends \
    apache2 git && \
    rm -rf /var/lib/apt/lists/* && \
    a2enmod cgid env alias auth_basic authn_core authn_file authz_core authz_user && \
    mkdir -p /srv/git && \
    chown www-data:www-data /srv/git

COPY git-http-server/git-http.conf /etc/apache2/conf-available/git-http.conf

# start.sh first removes the pid and socket files a killed Apache leaves behind, because a restarted
# container keeps them and the CGI helper cannot bind a socket whose file already exists.
RUN a2enconf git-http && \
    printf '%s\n' '#!/bin/sh' \
    'rm -f /var/run/apache2/apache2.pid /var/run/apache2/socks/*' \
    '/usr/local/bin/toyengine init-store || exit 1' \
    'exec /usr/sbin/apache2ctl -D FOREGROUND' \
    > /start.sh && chmod +x /start.sh

# Toy storage engine: the binary Git hooks call, and its data dir
# engine.log = this server's engine log
# store/ only exists with the localdir backend
# Per-repo node state is not here: it lives inside each repo, in /srv/git/<repo>.git/toyengine/
COPY --from=engine-build /out/toyengine /usr/local/bin/toyengine
# The hook shim under the names of the two hooks the engine uses. git-http.conf points core.hooksPath here.
COPY --chmod=755 engine/hooks/toyhook /usr/local/lib/toyengine/hooks/pre-receive
COPY --chmod=755 engine/hooks/toyhook /usr/local/lib/toyengine/hooks/reference-transaction
RUN mkdir -p /var/lib/toyengine && chown www-data:www-data /var/lib/toyengine

EXPOSE 80

CMD ["/start.sh"]
