FROM scratch
COPY bin/sagax-agent /sagax-agent
USER 1000:1000
ENTRYPOINT ["/sagax-agent"]
