FROM scratch
COPY gckweb /gckweb
ENV GCK_INDEX_DB=:memory:
USER 65532:65532
ENTRYPOINT ["/gckweb"]
