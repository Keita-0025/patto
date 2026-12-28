# patto 手動構築チェックリスト（AWS 東京 / Cloudflare）

初期構築は人間が AWS / Cloudflare コンソールで手動作成し、構成が固まった段階で `terraform import` により IaC へ回収する。AI が本番・開発環境のクラウド設定を直接変更しない前提の作業手順書。

## 1. 共通ルール（命名・タグ・秘密情報）

- **統一命名プレフィックス**: `patto-dev-*`
- **AWS リージョン**: 東京（`ap-northeast-1`）で統一する
- **共通タグ（AWS 全リソース必須）**:
  - `Project=patto`
  - `Env=dev`
- **秘密情報の扱い**:
  - TURN 親鍵（API Token）や AWS 鍵は Git・フロント環境変数（`VITE_.*(TOKEN|SECRET|KEY)`）・ログに絶対に出さない
  - 秘密値は作成直後に AWS SSM Parameter Store（`SecureString`）へ格納し、ローカルに平文メモを残さない

---

## 2. Cloudflare 側（$0 枠）

### 2.1 Cloudflare Pages（`apps/web`）

- [ ] Pages プロジェクト `patto-dev-web` を作成し、`Keita-0025/patto` に接続する
- [ ] ビルド設定を行う:
  - Production branch: `main`
  - Root directory: `apps/web`
  - Build command: `pnpm install --frozen-lockfile && pnpm run build`
  - Build output directory: `dist`
  - Node.js バージョン環境変数: `NODE_VERSION=22`
- [ ] 環境変数には公開設定のみ登録する（例: `VITE_API_BASE_URL`, `VITE_WS_URL`, `VITE_TURNSTILE_SITE_ID`）。`verify-web-guards.mjs` が `VITE_.*(TOKEN|SECRET|KEY)` を禁止しているため、公開用の Turnstile Site Key も `_KEY` を含まない変数名（`VITE_TURNSTILE_SITE_ID` 等）を使う
- [ ] デプロイ後、`apps/web/public/_headers` の厳格 CSP（`default-src 'none'` 等）がレスポンスヘッダに反映されていることを確認する
- [ ] 現行 `_headers` と `verify-web-guards.mjs` は `script-src 'self'`・`connect-src 'self' wss:`・`frame-src` 未許可で固定されているため、実 API（`https://<HTTP_API_ID>.execute-api.ap-northeast-1.amazonaws.com`）や Turnstile（`https://challenges.cloudflare.com`）を本番接続する段階で、`public/_headers` と `verify-web-guards.mjs` の allowlist を `needs-human` PR で更新する

### 2.2 Cloudflare Realtime TURN（相互 IP 秘匿の中継）

- [ ] Cloudflare ダッシュボードの **Calls / Realtime > TURN** で TURN Key を作成する（名称: `patto-dev-turn`）
- [ ] 発行された **TURN Key ID** を控える（非秘密値、Lambda 環境変数 `TURN_KEY_ID` に設定する）
- [ ] 作成時に 1 回だけ表示される **TURN API Token** を直ちに AWS SSM Parameter Store `/patto/dev/turn-api-token`（手順 3.2）へ登録する
- [ ] アプリ側では短命の TURN 一時クレデンシャルのみ発行する前提とし、親 API Token をフロントへ絶対に渡さない
- [ ] **Notifications** で Realtime TURN の無料枠（月 1,000 GB 等）超過前に気づける使用量アラート（Usage-based billing notification）を設定する

### 2.3 Cloudflare Turnstile（無料 Bot 対策）

- [ ] Turnstile ウィジェット `patto-dev-turnstile` を作成する（Hostname に Pages ドメインを登録）
- [ ] **Site Key** を Pages 環境変数（`VITE_TURNSTILE_SITE_ID`）へ設定する
- [ ] **Secret Key** を AWS SSM Parameter Store（`/patto/dev/turnstile-secret-key`, `SecureString`）へ登録する

### 2.4 WAF / Rate Limit 基本ルール（無料枠）

- [ ] 対象ゾーン（独自ドメイン利用時）で **Security > WAF > Rate limiting rules** に基本ルール `patto-dev-rate-limit` を作成する
  - 例: TURN クレデンシャル発行・WS 接続入口に対し、同一 IP あたり 10 秒 20 リクエスト超を Block（10 秒）
- [ ] Managed / Bot 対策の無料設定を有効化し、不審なバースト通信をエッジで遮断する

---

## 3. AWS 東京リージョン（`ap-northeast-1` / 月 $0〜数十円）

すべての作業前に AWS コンソール右上のリージョンが **アジアパシフィック（東京） `ap-northeast-1`** であることを確認する。

### 3.1 DynamoDB テーブル `patto-dev-main`

- [ ] テーブル名: `patto-dev-main`
- [ ] パーティションキー: `PK`（String）
- [ ] ソートキー: `SK`（String）
- [ ] タグ: `Project=patto`, `Env=dev`
- [ ] キャパシティモードを選択する:
  - **推奨（Always Free 枠 $0）**: Provisioned（プロビジョンド）で **25 RCU / 25 WCU**（アカウント全体で合計 25 RCU / 25 WCU まで永久無料枠）＋ Auto Scaling オフ
  - **オンデマンド（On-Demand）を選ぶ場合の注意点**: 無料枠対象外だが低トラフィックなら月数円〜数十円。スパイク時に自動拡張して課金が膨らむため、CloudWatch アラームおよび API Gateway スロットリング・Lambda 予約同時実行数上限と必ず併用する
- [ ] テーブル作成後、**追加設定 > Time to Live (TTL)** を有効化する（TTL 属性名: `ttl`）

### 3.2 SSM Parameter Store `SecureString`（$0）

- [ ] パラメータを作成:
  - 名前: `/patto/dev/turn-api-token`
  - レベル: **標準（Standard / $0）**
  - タイプ: **SecureString**（KMS キー: 既定の `alias/aws/ssm`）
  - 値: 手順 2.2 で取得した Cloudflare TURN API Token
  - タグ: `Project=patto`, `Env=dev`
- [ ] Turnstile 検証を使う場合は同様に `/patto/dev/turnstile-secret-key`（Standard / `SecureString`）を作成する
- [ ] `alias/aws/ssm` が指す実 KMS キー ID（`<AWS_SSM_KMS_KEY_ID>`）を KMS コンソールで確認し、手順 3.3 の `kms:Decrypt` に設定する

### 3.3 最小権限 IAM ロール `patto-dev-lambda-role`

- [ ] ロール名: `patto-dev-lambda-role`
- [ ] 信頼されたエンティティ: AWS サービス `lambda.amazonaws.com`
- [ ] タグ: `Project=patto`, `Env=dev`
- [ ] **`AdministratorAccess` や `*` リソース権限は絶対に付与しない**
- [ ] 以下の最小権限インラインポリシー `patto-dev-lambda-policy` のみを付与する（`<ACCOUNT_ID>`・`<WS_API_ID>`・`<AWS_SSM_KMS_KEY_ID>` は実値に置換）:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "DynamoDBMainTableOnly",
      "Effect": "Allow",
      "Action": [
        "dynamodb:GetItem",
        "dynamodb:PutItem",
        "dynamodb:UpdateItem",
        "dynamodb:DeleteItem",
        "dynamodb:Query",
        "dynamodb:BatchWriteItem",
        "dynamodb:ConditionCheckItem"
      ],
      "Resource": [
        "arn:aws:dynamodb:ap-northeast-1:<ACCOUNT_ID>:table/patto-dev-main",
        "arn:aws:dynamodb:ap-northeast-1:<ACCOUNT_ID>:table/patto-dev-main/index/*"
      ]
    },
    {
      "Sid": "SSMReadPattoDevParamsOnly",
      "Effect": "Allow",
      "Action": [
        "ssm:GetParameter"
      ],
      "Resource": [
        "arn:aws:ssm:ap-northeast-1:<ACCOUNT_ID>:parameter/patto/dev/turn-api-token",
        "arn:aws:ssm:ap-northeast-1:<ACCOUNT_ID>:parameter/patto/dev/turnstile-secret-key"
      ]
    },
    {
      "Sid": "KmsDecryptViaSsmOnly",
      "Effect": "Allow",
      "Action": [
        "kms:Decrypt"
      ],
      "Resource": "arn:aws:kms:ap-northeast-1:<ACCOUNT_ID>:key/<AWS_SSM_KMS_KEY_ID>",
      "Condition": {
        "StringEquals": {
          "kms:ViaService": "ssm.ap-northeast-1.amazonaws.com"
        }
      }
    },
    {
      "Sid": "ApiGatewayManageConnectionsOnly",
      "Effect": "Allow",
      "Action": [
        "execute-api:ManageConnections"
      ],
      "Resource": [
        "arn:aws:execute-api:ap-northeast-1:<ACCOUNT_ID>:<WS_API_ID>/dev/POST/@connections/*",
        "arn:aws:execute-api:ap-northeast-1:<ACCOUNT_ID>:<WS_API_ID>/dev/DELETE/@connections/*"
      ]
    },
    {
      "Sid": "CloudWatchLogsPattoDevApiOnly",
      "Effect": "Allow",
      "Action": [
        "logs:CreateLogGroup",
        "logs:CreateLogStream",
        "logs:PutLogEvents"
      ],
      "Resource": [
        "arn:aws:logs:ap-northeast-1:<ACCOUNT_ID>:log-group:/aws/lambda/patto-dev-api",
        "arn:aws:logs:ap-northeast-1:<ACCOUNT_ID>:log-group:/aws/lambda/patto-dev-api:*"
      ]
    }
  ]
}
```

### 3.4 Lambda 関数 `patto-dev-api`

- [ ] 関数名: `patto-dev-api`
- [ ] ランタイム: `provided.al2023`（Go バイナリ `bootstrap`、アーキテクチャ `arm64` 推奨）
- [ ] 実行ロール: 既存のロール `patto-dev-lambda-role` を指定する
- [ ] タグ: `Project=patto`, `Env=dev`
- [ ] メモリ・タイムアウト: 例 `128 MB`〜`256 MB` / タイムアウト `10 秒`
- [ ] **同時実行数（Concurrency）**: **予約済み同時実行数（Reserved concurrency）** を上限 `5`（または `10`）に設定し、ループや攻撃による課金暴走を物理遮断する
  - 注意: 新規 AWS アカウントはアカウント全体の同時実行数クォータが `10` の場合があり、未予約分を最低 `10` 残す制約により設定エラーになることがある。その場合は Service Quotas 緩和を申請するか、先に API Gateway スロットリングで上限を絞る
- [ ] 環境変数を設定する（平文の秘密鍵は入れず SSM パスのみ渡す）:
  - `APP_ENV=dev`
  - `DYNAMODB_TABLE=patto-dev-main`
  - `TURN_KEY_ID=<TURN_KEY_ID>`
  - `TURN_API_TOKEN_SSM_PARAM=/patto/dev/turn-api-token`
  - `TURNSTILE_SECRET_SSM_PARAM=/patto/dev/turnstile-secret-key`
- [ ] CloudWatch Logs ロググループ `/aws/lambda/patto-dev-api` の保持期間を **7 日**（または 14 日）に設定する

### 3.5 API Gateway（WebSocket + HTTP）

#### WebSocket API `patto-dev-ws`

- [ ] API タイプ: WebSocket API、名前: `patto-dev-ws`
- [ ] ルート選択式: `$request.body.action`
- [ ] ルート `$connect` / `$disconnect` / `$default` をすべて Lambda 関数 `patto-dev-api` に統合する
- [ ] ステージ名: `dev` でデプロイし、WebSocket URL（`wss://<WS_API_ID>.execute-api.ap-northeast-1.amazonaws.com/dev`）を控える
- [ ] ステージ `dev` の **スロットリング** を設定する（例: Rate `10` req/s、Burst `20`）
- [ ] `<WS_API_ID>` を手順 3.3 の IAM ポリシー `ApiGatewayManageConnectionsOnly` に反映する
- [ ] タグ: `Project=patto`, `Env=dev`

#### HTTP API `patto-dev-http`

- [ ] API タイプ: HTTP API、名前: `patto-dev-http`
- [ ] Lambda 関数 `patto-dev-api` へ統合し、必要ルート（例: `GET /health`, `POST /turn/credentials`, `POST /report`）を定義する
- [ ] ステージ名: `dev` でデプロイし、Endpoint URL を控える（`$default` ステージを使う場合、シェルコマンドでは単一引用符 `'<HTTP_API_ID>/$default'` で囲む）
- [ ] **CORS**: `Access-Control-Allow-Origin` は Cloudflare Pages のオリジンのみ許可（`*` は避ける）
- [ ] ステージの **スロットリング** を設定する（例: Rate `10` req/s、Burst `20`）
- [ ] タグ: `Project=patto`, `Env=dev`

### 3.6 AWS Budgets（$1 アラート設定）

- [ ] **AWS Billing and Cost Management > Budgets** でコスト予算 `patto-dev-monthly-1usd` を作成する
- [ ] 期間: 毎月（Monthly）、予算額: **1.00 USD**
- [ ] 通知しきい値を設定する:
  - 実績（Actual）80%（0.80 USD）でメール通知
  - 実績（Actual）100%（1.00 USD）でメール通知
  - 予測（Forecasted）100%（1.00 USD）でメール通知

---

## 4. 将来の `terraform import` 回収メモ

手動構築が完了したリソースの ARN / ID は、下記テンプレートに記録しておく。実値の記録先はローカル管理（または非公開メモ）とし、**秘密鍵や API Token 自体は絶対に記録・コミットしない**。

| クラウド | リソース種別（Terraform） | 統一名称 | ARN / ID（手動記入） | `terraform import` コマンド雛形 | 作成日 | メモ |
|---|---|---|---|---|---|---|
| AWS | `aws_dynamodb_table.main` | `patto-dev-main` | `arn:aws:dynamodb:ap-northeast-1:<ACCOUNT_ID>:table/patto-dev-main` | `terraform import aws_dynamodb_table.main patto-dev-main` | | 25 RCU/WCU, TTL=`ttl` |
| AWS | SSM `SecureString`（TF import 対象外） | `/patto/dev/turn-api-token` | `arn:aws:ssm:ap-northeast-1:<ACCOUNT_ID>:parameter/patto/dev/turn-api-token` | import せず `data` 参照または Lambda 環境変数で名前渡し | | 秘密値を state へ入れない |
| AWS | SSM `SecureString`（TF import 対象外） | `/patto/dev/turnstile-secret-key` | `arn:aws:ssm:ap-northeast-1:<ACCOUNT_ID>:parameter/patto/dev/turnstile-secret-key` | import せず `data` 参照または Lambda 環境変数で名前渡し | | Turnstile 利用時のみ |
| AWS | `aws_iam_role.lambda` | `patto-dev-lambda-role` | `arn:aws:iam::<ACCOUNT_ID>:role/patto-dev-lambda-role` | `terraform import aws_iam_role.lambda patto-dev-lambda-role` | | 最小権限のみ |
| AWS | `aws_iam_role_policy.lambda` | `patto-dev-lambda-policy` | `patto-dev-lambda-role:patto-dev-lambda-policy` | `terraform import aws_iam_role_policy.lambda patto-dev-lambda-role:patto-dev-lambda-policy` | | |
| AWS | `aws_lambda_function.api` | `patto-dev-api` | `arn:aws:lambda:ap-northeast-1:<ACCOUNT_ID>:function:patto-dev-api` | `terraform import aws_lambda_function.api patto-dev-api` | | Reserved concurrency 設定済み |
| AWS | `aws_cloudwatch_log_group.api` | `/aws/lambda/patto-dev-api` | `arn:aws:logs:ap-northeast-1:<ACCOUNT_ID>:log-group:/aws/lambda/patto-dev-api` | `terraform import aws_cloudwatch_log_group.api /aws/lambda/patto-dev-api` | | Retention 7d |
| AWS | `aws_apigatewayv2_api.ws` | `patto-dev-ws` | `<WS_API_ID>` | `terraform import aws_apigatewayv2_api.ws <WS_API_ID>` | | WebSocket API |
| AWS | `aws_apigatewayv2_stage.ws_dev` | `dev` | `<WS_API_ID>/dev` | `terraform import aws_apigatewayv2_stage.ws_dev <WS_API_ID>/dev` | | スロットリング設定済み |
| AWS | `aws_apigatewayv2_api.http` | `patto-dev-http` | `<HTTP_API_ID>` | `terraform import aws_apigatewayv2_api.http <HTTP_API_ID>` | | HTTP API |
| AWS | `aws_apigatewayv2_stage.http_dev` | `dev` | `<HTTP_API_ID>/dev` | `terraform import aws_apigatewayv2_stage.http_dev <HTTP_API_ID>/dev` | | スロットリング設定済み |
| AWS | `aws_budgets_budget.monthly_1usd` | `patto-dev-monthly-1usd` | `<ACCOUNT_ID>:patto-dev-monthly-1usd` | `terraform import aws_budgets_budget.monthly_1usd <ACCOUNT_ID>:patto-dev-monthly-1usd` | | 1.00 USD アラート |
| Cloudflare | `cloudflare_pages_project.web` | `patto-dev-web` | `<CF_ACCOUNT_ID>/patto-dev-web` | `terraform import cloudflare_pages_project.web <CF_ACCOUNT_ID>/patto-dev-web` | | `apps/web` |
| Cloudflare | Realtime TURN Key | `patto-dev-turn` | `<TURN_KEY_ID>` | 手動管理（プロバイダ対応状況を確認後に import） | | API Token は SSM 保管 |
| Cloudflare | `cloudflare_turnstile_widget.web` | `patto-dev-turnstile` | `<CF_ACCOUNT_ID>/<TURNSTILE_SITE_KEY>` | `terraform import cloudflare_turnstile_widget.web <CF_ACCOUNT_ID>/<TURNSTILE_SITE_KEY>` | | Site Key のみフロント利用 |
| Cloudflare | `cloudflare_ruleset.rate_limit` | `patto-dev-rate-limit` | `zones/<CF_ZONE_ID>/<RULESET_ID>` | `terraform import cloudflare_ruleset.rate_limit zones/<CF_ZONE_ID>/<RULESET_ID>` | | Provider v5 形式（v4 は `zone/...`） |

### 回収時の注意点

- `aws_ssm_parameter`（`SecureString`）を `terraform import` すると復号済み秘密値が `terraform.tfstate` に書き込まれる（`lifecycle { ignore_changes = [value] }` では state 混入を防げない）。秘密値パラメータは `terraform import` 対象外とし、Terraform からはパラメータ名のみ Lambda へ渡すか `data` 参照に留める（やむを得ず管理する場合は state 暗号化と厳格な権限管理、または Terraform 1.11+ の `value_wo` を利用する）。
- `terraform import` 実行後は必ず `terraform plan` で意図しない変更・再作成がないことを確認してから適用する。
