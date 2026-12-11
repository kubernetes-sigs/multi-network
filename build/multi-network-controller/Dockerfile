# Copyright (c) 2026 The Kubernetes Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
FROM --platform=$BUILDPLATFORM golang:1.27 AS build

ARG TARGETOS=linux
ARG TARGETARCH

ENV GO111MODULE=on

WORKDIR /app

COPY go.mod .
COPY go.sum .

RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -ldflags "-extldflags -static" -o multi-network-controller ./cmd/multi-network-controller

FROM gcr.io/distroless/static:nonroot

WORKDIR /

COPY --from=build /app/multi-network-controller .

USER 65532:65532

ENTRYPOINT ["/multi-network-controller"]
CMD ["run"]
