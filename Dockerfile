# hfhub — HuggingFace 存储管理器
# 多阶段构建：golang 构建静态二进制 → alpine 运行
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY internal/ internal/
COPY *.go ./
# web 嵌入需要目录存在
COPY web/ web/
ENV CGO_ENABLED=0 GOFLAGS=-mod=mod
RUN go build -trimpath -ldflags "-s -w" -o /out/hfhub .

FROM alpine:3.20
RUN adduser -D -u 1000 hfhub
COPY --from=build /out/hfhub /usr/local/bin/hfhub
USER hfhub
ENV HFHUB_HOME=/data
VOLUME ["/data"]
EXPOSE 8787
ENTRYPOINT ["/usr/local/bin/hfhub"]
CMD ["-addr", "0.0.0.0:8787"]
