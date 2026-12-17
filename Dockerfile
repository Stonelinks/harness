FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

RUN apt-get update \
    && apt-get install -y --no-install-recommends sudo \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --uid 1000 --user-group --create-home --shell /bin/bash dev \
    && echo 'dev ALL=(ALL) NOPASSWD:ALL' >/etc/sudoers.d/dev

USER 1000:1000
WORKDIR /home/dev/harness
ENV HARNESS_BOOTSTRAP_CONTAINER=1
COPY --chown=dev:dev . .
RUN bin/bootstrap
CMD ["bash", "-c", "source ./env.sh && mise run check"]
