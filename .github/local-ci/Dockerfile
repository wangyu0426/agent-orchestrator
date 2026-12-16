FROM ghcr.io/actions/actions-runner:latest

ARG HOST_UID=1000
ARG HOST_GID=1000

USER root

RUN set -eu; \
    if [ "$HOST_GID" != "0" ] && [ "$HOST_GID" != "1001" ]; then \
        existing_group="$(getent group "$HOST_GID" | cut -d: -f1 || true)"; \
        if [ -n "$existing_group" ] && [ "$existing_group" != "runner" ]; then \
            groupmod -g 65532 "$existing_group" 2>/dev/null || groupdel "$existing_group" 2>/dev/null || true; \
        fi; \
        groupmod -o -g "$HOST_GID" runner; \
    fi; \
    if [ "$HOST_UID" != "0" ] && [ "$HOST_UID" != "1001" ]; then \
        existing_user="$(getent passwd "$HOST_UID" | cut -d: -f1 || true)"; \
        if [ -n "$existing_user" ] && [ "$existing_user" != "runner" ]; then \
            usermod -d /nonexistent -u 65532 "$existing_user" 2>/dev/null || userdel "$existing_user" 2>/dev/null || true; \
        fi; \
        usermod -d /nonexistent runner; \
        usermod -o -u "$HOST_UID" -g runner runner; \
        usermod -d /home/runner runner; \
    fi; \
    chown "${HOST_UID}:${HOST_GID}" /home/runner

USER runner
