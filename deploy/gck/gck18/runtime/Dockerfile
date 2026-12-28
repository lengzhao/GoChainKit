FROM python:3.12-alpine
RUN apk add --no-cache bash curl openssl socat procps
WORKDIR /native
COPY scripts scripts
COPY runbin runbin
COPY start.sh .
CMD ["bash","start.sh"]
