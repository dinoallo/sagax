FROM scratch
COPY bin/sagaxd /sagaxd
ENTRYPOINT ["/sagaxd"]
