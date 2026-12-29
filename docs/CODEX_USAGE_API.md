# Codex 上游额度查询

`GET /v1/codex/usage` 用中转 API Key 查询所属分组中唯一 OpenAI OAuth 账号的 5 小时和 7 天额度。分组内的 Key 共享同一个上游额度。接口不接收账号或分组选择参数。

服务读取最近一次由网关或后台刷新保存的上游快照。查询不会调用模型、产生推理费用或主动刷新 OpenAI。其他客户端的消耗可能延迟反映，请结合 `updated_at` 判断。原有 `/v1/usage` 继续返回中转计费数据。

## CC Switch

在 Codex 供应商卡片的「更多」中打开「配置用量查询」，启用「自定义」，将以下整段代码放入提取器。保留供应商变量，点击「测试脚本」，建议每 5 分钟查询一次。

```javascript
({
  request: {
    url: "{{baseUrl}}".replace(/\/+$/, "").replace(/\/v1$/, "") + "/v1/codex/usage",
    method: "GET",
    headers: { "Authorization": "Bearer {{apiKey}}" }
  },
  extractor: function (response) {
    const rows = [];
    function add(name, window) {
      if (!window || typeof window.remaining_percent !== "number") return;
      const notes = [];
      if (window.reset_at) notes.push("重置 " + window.reset_at);
      if (response.updated_at) notes.push("更新 " + response.updated_at);
      rows.push({
        planName: name,
        isValid: true,
        total: 100,
        used: window.used_percent,
        remaining: window.remaining_percent,
        unit: "%",
        extra: notes.join(" · ")
      });
    }
    add("Codex 5 小时", response.five_hour);
    add("Codex 7 天", response.seven_day);
    return rows.length ? rows : {
      planName: "Codex",
      extra: "暂无有效额度记录，请等待上游用量更新"
    };
  }
})
```

## 请求与响应

使用供应商基础地址和当前 Key 的环境变量。基础地址不带 `/v1` 时可直接执行以下命令。

```bash
curl -fsS -H "Authorization: Bearer ${API_KEY}" "${BASE_URL%/}/v1/codex/usage"
```

成功响应示例（HTTP 200）

```json
{
  "updated_at": "2026-12-29T02:00:00Z",
  "five_hour": { "used_percent": 18, "remaining_percent": 82, "reset_at": "2026-12-29T06:00:00Z" },
  "seven_day": { "used_percent": 37, "remaining_percent": 63, "reset_at": "2027-01-03T02:00:00Z" }
}
```

时间为 RFC 3339 格式，未知时返回 `null`。缺少有效数据或旧用量已过重置时间时，对应窗口返回 `null`。上游明确报告已用 0% 时保留 100% 剩余，已过期的重置时间不再展示。两项百分比范围为 0 至 100。

| 状态码 | 含义 |
| --- | --- |
| 401 | Key 缺失或无效 |
| 403 | 分组未开放、Key 无权访问，或未通过网关用量资格校验 |
| 409 | 分组未绑定唯一有效的 OpenAI OAuth 主账号，包括混合及多账号分组 |
| 429 | 触发网关限额 |
| 503 | 额度数据暂时不可读取 |

## 部署配置

在应用容器的环境变量 `CODEX_USAGE_GROUP_IDS` 中填入允许查询的 OpenAI 分组 ID，用英文逗号分隔。默认关闭。只有明确列入且仅绑定一个启用的 OAuth 主账号的分组可用。分组中即使有临时停用的第二个账号也不会开放。绑定或更换账号前请确认分组下所有 Key 均可查看该账号的汇总额度。移除分组 ID 并重建应用容器即可关闭。
