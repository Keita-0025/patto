# patto

ランダムチャットを入口に、気が合ったらそのまま音声通話へ移れる匿名リアルタイムアプリ。

## 構成

- **入口・フロント・音声中継**: Cloudflare（DNS / WAF / Turnstile / Pages / Realtime TURN）
- **バックエンド・DB**: AWS 東京（API Gateway WebSocket & HTTP / Go Lambda / DynamoDB 1本 / SSM Parameter Store）
- **通話**: 標準 WebRTC + Cloudflare TURN 強制リレー（`iceTransportPolicy: "relay"` で相互 IP 秘匿）

## 運用方針

- 初期インフラはコンソールで手動構築し、固まった後に `terraform import` で IaC 化する
- 開発ルールは [AGENTS.md](./AGENTS.md) を参照
