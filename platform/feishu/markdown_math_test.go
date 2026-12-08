package feishu

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestNormalizeFeishuMath_ReportedExample(t *testing.T) {
	const raw = `先拿到同一份全局基准权重 $\theta^{(t)}$（在主机内存里留个底，`
	const want = `先拿到同一份全局基准权重 θ⁽ᵗ⁾（在主机内存里留个底，`

	if got := normalizeFeishuMath(raw); got != want {
		t.Fatalf("normalizeFeishuMath() = %q, want %q", got, want)
	}
	if got := normalizeFeishuMarkdown(raw); got != want {
		t.Fatalf("normalizeFeishuMarkdown() = %q, want %q", got, want)
	}

	// Plain-text reply path (no markdown indicators).
	msgType, body := buildReplyContent(raw)
	if msgType != larkim.MsgTypeText {
		t.Fatalf("buildReplyContent msgType = %q, want %q", msgType, larkim.MsgTypeText)
	}
	var payload struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal([]byte(body), &payload); err != nil {
		t.Fatalf("unmarshal text payload: %v", err)
	}
	if payload.Text != want {
		t.Fatalf("buildReplyContent text = %q, want %q", payload.Text, want)
	}

	// Card reply paths.
	for _, tc := range []struct {
		name string
		card string
	}{
		{name: "buildCardJSON", card: buildCardJSON("**说明**：" + raw)},
		{name: "buildCardJSONWithStatusFooter", card: buildCardJSONWithStatusFooter(raw, "done")},
		{name: "buildRichCard", card: buildRichCard(core.CardStatusDone, "", nil, raw, false, "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contents := strings.Join(collectCardMarkdownContents(t, tc.card), "\n")
			if !strings.Contains(contents, want) {
				t.Fatalf("%s markdown = %q, want to contain %q", tc.name, contents, want)
			}
		})
	}
}

func TestNormalizeFeishuMath_Formulas(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "sgd update",
			in:   `$\theta^{(t+1)} = \theta^{(t)} - \eta \nabla L(\theta^{(t)})$`,
			want: `θ⁽ᵗ⁺¹⁾ = θ⁽ᵗ⁾ - η ∇ L(θ⁽ᵗ⁾)`,
		},
		{
			name: "attention formula",
			in:   `$\text{Attention}(Q, K, V) = \text{softmax}\left(\frac{QK^T}{\sqrt{d_k}}\right)V$`,
			want: `Attention(Q, K, V) = softmax(QKᵀ/√dₖ)V`,
		},
		{
			name: "sum with scripts",
			in:   `$\sum_{i=1}^{n} x_i^2$`,
			want: `∑ᵢ₌₁ⁿ xᵢ²`,
		},
		{
			name: "blackboard bold and fallback superscript",
			in:   `$\Delta W = B A \in \mathbb{R}^{d \times k}$`,
			want: `Δ W = B A ∈ ℝ^(d × k)`,
		},
		{
			name: "subscript fallback for missing unicode letter",
			in:   `$\mathbf{W}_Q$ 和 $\mathbf{W}_{batch}$`,
			want: `W_Q 和 W_(batch)`,
		},
		{
			name: "expectation with distribution",
			in:   `$\mathbb{E}_{x \sim p}[f(x)]$`,
			want: `𝔼_(x ∼ p)[f(x)]`,
		},
		{
			name: "fractions compound and simple",
			in:   `$\frac{1}{2}$ 和 $\frac{a+b}{c-d}$`,
			want: `1/2 和 (a+b)/(c-d)`,
		},
		{
			name: "roots",
			in:   `$\sqrt{x}$ $\sqrt{a+b}$ $\sqrt{(a+b)}$ $\sqrt[3]{n}$`,
			want: `√x √(a+b) √(a+b) ∛n`,
		},
		{
			name: "accents and optimal star",
			in:   `$\hat{y}_i$ $\hat{\theta}^{(t)}$ $\bar{x}$ $\tilde{x}$ $\vec{v}$ $\theta^*$`,
			want: "y\u0302ᵢ θ\u0302⁽ᵗ⁾ x\u0304 x\u0303 v\u20d7 θ∗",
		},
		{
			name: "norms and inner product",
			in:   `$\|x\|_2 \le 1$, $\langle q, k \rangle$`,
			want: `‖x‖₂ ≤ 1, ⟨q, k⟩`,
		},
		{
			name: "big-O and scientific notation",
			in:   `$O(n \log n)$, $\alpha \approx 10^{-4}$`,
			want: `O(n log n), α ≈ 10⁻⁴`,
		},
		{
			name: "latex paren and bracket delimiters",
			in:   `行内 \(\theta^{(t)}\) 和块级 \[\alpha + \beta = \gamma\]`,
			want: `行内 θ⁽ᵗ⁾ 和块级 α + β = γ`,
		},
		{
			name: "block double dollar loss",
			in:   "损失函数：\n$$\n\\mathcal{L}(\\theta) = -\\frac{1}{N} \\sum_{i=1}^{N} \\log p_\\theta(y_i \\mid x_i)\n$$",
			want: "损失函数：\nL(θ) = -1/N ∑ᵢ₌₁ᴺ log p_θ(yᵢ ∣ xᵢ)",
		},
		{
			name: "matrix and aligned environments",
			in:   `$$\begin{bmatrix} 1 & 0 \\ 0 & 1 \end{bmatrix}$$`,
			want: `[1, 0; 0, 1]`,
		},
		{
			name: "cases environment",
			in:   `$$f(x) = \begin{cases} x & x \ge 0 \\ -x & x < 0 \end{cases}$$`,
			want: "f(x) = {\n  x, x ≥ 0\n  -x, x < 0\n}",
		},
		{
			name: "markdown table with math cells",
			in:   "| 参数 | 含义 |\n| --- | --- |\n| $\\theta^{(t)}$ | $\\alpha_i$ |",
			want: "| 参数 | 含义 |\n| --- | --- |\n| θ⁽ᵗ⁾ | αᵢ |",
		},
		{
			name: "single letter variables",
			in:   `当 $x$ 趋近 $N$ 时`,
			want: `当 x 趋近 N 时`,
		},
		{
			name: "cjk inside text command allowed",
			in:   `$\text{损失}_i = 0$`,
			want: `损失ᵢ = 0`,
		},
		{
			name: "unknown command preserved",
			in:   `$\myop(\theta)$`,
			want: `\myop(θ)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeFeishuMath(tt.in); got != tt.want {
				t.Fatalf("normalizeFeishuMath(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestNormalizeFeishuMath_PreservesNonMathAndProtectedRanges(t *testing.T) {
	tests := []struct {
		name string
		in   string
	}{
		{name: "single currency", in: "价格是 $100 左右"},
		{name: "two currencies in sentence", in: "价格是 $100，折扣后 $80。"},
		{name: "currency range hyphen", in: "预算在 $50-$100 之间"},
		{name: "currency range tilde", in: "区间 $10 ~ $20"},
		{name: "currency tight chinese", in: "从$10涨到$20"},
		{name: "currency comma tight", in: "($100,$200)"},
		{name: "table currency cells", in: "| 项目 | 费用 |\n| --- | --- |\n| A | $100 |\n| B | $200 |"},
		{name: "table cross-cell dollars", in: "| $100 | $200 |"},
		{name: "shell path vars", in: "执行 echo $HOME/$USER"},
		{name: "shell brace vars", in: "执行 echo ${FOO}/${BAR}"},
		{name: "shell spaced vars", in: "a = $FOO and b = $BAR"},
		{name: "plain uppercase token", in: "币种 $USD$"},
		{name: "pure digits wrapped", in: "$100$"},
		{name: "escaped dollar", in: `\$100 和 \$\theta\$`},
		{name: "escaped prose brackets", in: `\[TODO\] 待办与 \(1\) 第一点`},
		{name: "inline code", in: "代码 `$\theta^{(t)}$` 不应被改写"},
		{name: "fenced code", in: "```latex\n$\\theta^{(t)}$\n```"},
		{name: "unclosed fence", in: "```latex\n$\\theta^{(t)}$"},
		{name: "link destination", in: "[doc](https://example.com/$a$/$b$)"},
		{name: "unclosed inline streaming", in: `先拿到 $\theta^{(t)`},
		{name: "unclosed block streaming", in: `$$\theta^{(t)}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeFeishuMath(tt.in); got != tt.in {
				t.Fatalf("normalizeFeishuMath(%q) = %q, want unchanged", tt.in, got)
			}
		})
	}
}

func TestNormalizeFeishuMarkdown_MathAndBoldInteraction(t *testing.T) {
	tests := []struct {
		name       string
		in         string
		want       string
		wantStrong int
	}{
		{
			name:       "bold wrapping math with superscript followed by cjk",
			in:         `先拿到**$\theta^{(t)}$**权重`,
			want:       `先拿到**θ⁽ᵗ⁾** 权重`,
			wantStrong: 1,
		},
		{
			name:       "bold wrapping simple greek letter stays clean intraword",
			in:         `计算**$\theta$**的值`,
			want:       `计算**θ**的值`,
			wantStrong: 1,
		},
		{
			name:       "star superscript does not trigger markdown italic",
			in:         `比较$\theta^*$和$\phi^*$的差异`,
			want:       `比较θ∗和ϕ∗的差异`,
			wantStrong: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeFeishuMarkdown(tt.in)
			if got != tt.want {
				t.Fatalf("normalizeFeishuMarkdown(%q) = %q, want %q", tt.in, got, tt.want)
			}
			if n := countStrongNodes(got); n != tt.wantStrong {
				t.Fatalf("goldmark strong nodes for %q = %d, want %d", got, n, tt.wantStrong)
			}
		})
	}
}

func TestNormalizeFeishuMath_Idempotent(t *testing.T) {
	inputs := []string{
		`先拿到同一份全局基准权重 $\theta^{(t)}$（在主机内存里留个底，`,
		`$\theta^{(t+1)} = \theta^{(t)} - \eta \nabla L(\theta^{(t)})$`,
		`$$\mathcal{L}(\theta) = -\frac{1}{N} \sum_{i=1}^{N} \log p_\theta(y_i \mid x_i)$$`,
		`先拿到**$\theta^{(t)}$**权重`,
		`价格是 $100，折扣后 $80。`,
	}
	for _, in := range inputs {
		once := normalizeFeishuMarkdown(in)
		twice := normalizeFeishuMarkdown(once)
		if twice != once {
			t.Fatalf("normalize twice changed %q -> %q -> %q", in, once, twice)
		}
	}
}
