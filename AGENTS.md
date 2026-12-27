# AGENTS.md — patto 開発憲法

`patto`（ランダムチャット＋音声通話・Public リポジトリ）の設計・実装・レビュー規約。
同じミスが 2 回起きたら、この文書に注意書きを足すのではなく **型・Lint・テスト・CI（ガードレール）へ昇格し、機械化された散文はここから消す**。

## 1. 最優先コマンド（ローカルと CI で同一）

```bash
make verify   # 準備後は Go / Web の Lint・型・依存境界・テスト・スモーク検証を一括実行
```

## 2. プロダクトとインフラの前提

- **構成**: Cloudflare（DNS / WAF / Turnstile / Pages / Realtime TURN）× AWS 東京（API Gateway WS/HTTP / Go Lambda / DynamoDB 1本 / SSM Parameter Store）。
- **将来拡張の境界**: 初期は DynamoDB 1本・標準 WebRTC + TURN・匿名ゲスト UUID で開始し、将来 Docker/ECS・Neon/RDS・OAuth 昇格・LiveKit へ移行できるよう外部境界のみ小さな interface に切る（実装が1つの内部ロジックに不要な interface は作らない）。
- **インフラ操作**: 初期は人間がコンソールで手動構築し、固まった最後に `terraform import` する。AI が AWS / Cloudflare の本番設定を直接書き換えない。

## 3. ルールと強制手段（対応表）

| ルール | 強制手段（ガードレール） |
|---|---|
| 秘密鍵（TURN 親鍵・AWS 鍵）を Git・フロント・ログに出さない（`VITE_.*(TOKEN\|SECRET\|KEY)` 禁止） | GitHub Push Protection / Gitleaks / `dist/` 検査 / CodeRabbit |
| 相互 IP 秘匿（`iceTransportPolicy: "relay"` 必須・`relay` 以外の ICE 候補を送信/中継しない） | `callClient.ts` 実行時ガード＋Go シグナリング検証＋保護ユニットテスト |
| 画面から `RTCPeerConnection` / `WebSocket` を直接使わない（`callClient.ts` / `wsClient.ts` 経由） | Biome `noRestrictedGlobals`（違反テスト付き） |
| Go 業務モジュールから AWS SDK / `net/http` / `rand` / `time.Now` へ依存しない | `apps/api/internal/arch_test.go`（違反テスト付き） |
| 脆弱性（XSS・インジェクション等）・チャット本文の HTML 解釈禁止・外部URL自動展開禁止 | CodeQL（Go / JS-TS / Actions）＋CSP（`_headers` 保護） |
| 検査側を緩めて通さない（テスト削除・`.skip`/`t.Skip`・無断の `//nolint`/`biome-ignore`/`@ts-ignore` 禁止） | CI 差分ゲート（例外は該当行限定＋理由＋期限＋本人承認、安全系は抑制禁止） |
| `main` 直接 push 禁止・危ない領域は自動マージ停止 | GitHub Rulesets ＋ Auto-merge ゲート（`needs-human`） |

## 4. 人間確認（`needs-human`）を必須にする危険領域

以下を含む PR は自動マージせず、必ず人間の確認を待つ：
- TURN 鍵発行・TTL・レート制限・BAN / 通報ロジック
- `callClient.ts`（WebRTC / `relay` 強制）・CSP（`_headers`）
- `AGENTS.md`・`.github/**`・Lint/型/境界設定・依存関係追加・IAM / Terraform

## 5. テスト・コメント・PR の最小基準

- **テスト MUST**: 純粋ドメイン（マッチング競合・通話状態遷移・ブロック/BAN・ICE フィルタ）、境界バリデーション、Lint/アーキテクチャ境界の違反テスト、主要導線のスモーク検証、バグ回帰テスト。
- **テスト MUST NOT**: 脆い UI スナップショット、モック呼び出し回数だけの検証、型チェック重複、実時間待ち（`sleep`）。
- **コメント**: 読めば分かる説明・ステップ番号・コメントアウト残骸は禁止。コード単体から読めない外部仕様の Why のみ 1〜2 行で許可。
- **PR / コミット**: 1 PR＝1 トピック（目安 200〜300 行以内）。コミットは本質が一発で分かる短い日本語。
