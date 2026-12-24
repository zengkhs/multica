"use client";

import { useState, type ComponentType } from "react";
import Link from "@/features/landing/components/landing-link";
import {
  ArrowRight,
  ArrowUpRight,
  Bot,
  Check,
  CheckCircle2,
  Clock,
  Code2,
  Copy,
  Database,
  Layers,
  ListChecks,
  LockKeyhole,
  MessageSquare,
  Plus,
  Server,
  ShieldCheck,
  Terminal,
  Workflow,
} from "@multica/ui/icons";
import { cn } from "@multica/ui/lib/utils";
import { HERO_PROVIDERS } from "../components/provider-marks";
import { docsHrefForLocale, toLandingDictionaryLocale, useLocale } from "../i18n";
import { useDashboardCtaHref } from "../utils/use-dashboard-cta";
import { Container, Section, SectionHeader, Eyebrow, actionClassName, focusRing } from "./primitives";
import { SitePage } from "./site-page";
import { HeroDemo } from "./demo/hero-demo";
import { AutopilotsVisual, ChatVisual, RuntimesVisual, SkillsVisual, WorkflowVisual } from "./demo/feature-visuals";

const VISUAL_FEATURES = [
  { id: "runtimes", visual: RuntimesVisual },
  { id: "autopilots", visual: AutopilotsVisual },
  { id: "chat", visual: ChatVisual },
  { id: "workflows", visual: WorkflowVisual },
  { id: "skills", visual: SkillsVisual },
] as const;

const VISUAL_COPY = {
  zh: {
    title: "为研发团队的 Coding Agent 而生",
    items: {
      runtimes: {
        title: "接入团队的每一台电脑与服务器",
        body: "一条命令接入笔记本或团队服务器，自动识别 Antigravity、Claude Code、Codex 等编码工具，全部运行在自有基础设施上。",
        alt: "运行时页面：列出两台团队机器及其自动识别的编码工具",
      },
      autopilots: {
        title: "自动化在后台持续跑定时巡检",
        body: "报错分诊、不稳定单测和依赖升级按计划在后台运行，合上电脑也不中断，早上回来直接审 PR 拍板。",
        alt: "自动化列表：五个定时计划，以及各自的智能体和下次运行时间",
      },
      chat: {
        title: "在聊天里 @ 智能体",
        body: "在飞书、钉钉、企业微信、Slack 等渠道里都可以。智能体会读完对话、建好任务，然后开工。",
        alt: "团队聊天频道：@ 编码智能体后，智能体在频道里回复并附上新建的任务链接",
      },
      workflows: {
        title: "工作流把每一步交接好",
        body: "给每个状态指定负责人。任务进入下一步，就自动交给这一步的智能体或同事。",
        alt: "「交付一个功能」工作流：方案、开发、代码审查、审批到已上线，每一步指定负责人",
      },
      skills: {
        title: "全队共享的技能",
        body: "团队做一件事的方法只要写一次，每个智能体都会照着做。",
        alt: "技能列表：团队写好的五个技能，以及用到它们的智能体",
      },
    },
  },
  en: {
    title: "Built for your team's coding agents",
    items: {
      runtimes: {
        title: "Connect every machine and server",
        body: "One command connects a laptop or team server and auto-detects Antigravity, Claude Code, Codex, and more — all on your own infrastructure.",
        alt: "Runtimes page listing two team machines and their detected coding tools",
      },
      autopilots: {
        title: "Scheduled checks run in the background",
        body: "Triage, flaky tests, and dependency upgrades run on a schedule even with your laptop closed; review PRs in the morning.",
        alt: "Autopilots list with five schedules, their agents, and next run times",
      },
      chat: {
        title: "@ an agent from chat",
        body: "From Feishu, DingTalk, WeCom, or Slack — the agent reads the thread, creates the task, and gets to work.",
        alt: "Team chat channel where an agent replies with a link to the task it created",
      },
      workflows: {
        title: "Workflows hand off each step",
        body: "Assign an owner or agent to every status. Moving a task forward hands it off automatically.",
        alt: "Ship-a-feature workflow from spec to shipped with an owner on each step",
      },
      skills: {
        title: "Shared team skills",
        body: "Document how your team does a task once; every agent follows the same playbook.",
        alt: "Skills list with five team skills and the agents using them",
      },
    },
  },
};

const COPY = {
  zh: {
    eyebrow: "自托管部署 · 内网可用",
    headline: "把团队的 Coding Agent 放进同一张内网看板。",
    lead: "部署在自有服务器或内网环境，任务、代码与运行记录全部留在自己的基础设施里。接入团队已经在用的编码工具，让研发协作与后台自动化持续运转，每一步都由人把关。",
    enter: "进入工作台",
    docs: "部署文档",
    badge: "内网部署 · 数据自主可控",
    terminalTitle: "快速启动 · Docker Compose",
    terminalCopy: "复制命令",
    terminalCopied: "已复制",
    terminalLines: [
      "# 1. 准备配置并启动服务",
      "cp .env.example .env && vi .env",
      "docker compose -f docker-compose.selfhost.yml up -d",
      "",
      "# 2. 检查服务就绪状态",
      "curl -fsS http://localhost:8080/readyz",
      "",
      "✓ backend / frontend / postgres  运行中",
    ],
    highlights: [
      { icon: LockKeyhole, title: "数据留在内网", body: "任务、评论、附件与执行日志落在自有数据库，不经过任何第三方中转。" },
      { icon: Server, title: "Docker / Kubernetes", body: "提供 Compose 编排与 Helm Chart，支持内网镜像仓库与离线环境。" },
      { icon: ShieldCheck, title: "对接现有身份体系", body: "支持研发云 SSO、邮箱与 SMTP，按工作区隔离成员与权限。" },
      { icon: Layers, title: "无人为容量限制", body: "智能体数量、并发与运行时节点由自己的硬件决定，按实际资源扩展。" },
    ],
    quickTitle: "三步完成部署",
    quickLead: "从拉取编排文件到接入第一台运行时，全程在自己的环境中完成。",
    steps: [
      {
        no: "01",
        title: "配置环境变量",
        body: "设置 JWT_SECRET、数据库与邮件服务，按需开启 SSO 与内网模型提供方。",
        code: "cp .env.example .env",
      },
      {
        no: "02",
        title: "启动服务并初始化",
        body: "启动后端、前端与 PostgreSQL，数据库迁移在启动时自动完成。",
        code: "docker compose -f docker-compose.selfhost.yml up -d",
      },
      {
        no: "03",
        title: "接入运行时",
        body: "在开发机执行一条命令连接工作台，自动检测本机已安装的编码 Agent。",
        code: "multica daemon start",
      },
    ],
    featuresTitle: "为自托管研发团队准备的能力",
    featuresLead: "保留完整的项目协作与自动化能力，同时让部署、数据与运维完全掌握在自己手里。",
    features: [
      { icon: ListChecks, title: "共享任务看板", body: "人与智能体在同一张看板上领取任务、记录进度、交接上下文，不再散落在各自的终端里。" },
      { icon: Bot, title: "接入现有编码工具", body: "自动识别 Antigravity、Claude Code、Codex、CodeBuddy 等 CLI，无需替换团队习惯的工具。" },
      { icon: Workflow, title: "工作流与人工验收", body: "为每个状态指定负责人或智能体，任务流转到审批节点时由研发同事拍板合入。" },
      { icon: Clock, title: "后台定时巡检", body: "报错分诊、不稳定单测与依赖升级按计划在后台运行，合上电脑也不中断。" },
      { icon: Code2, title: "团队技能库", body: "把团队做一件事的方法写一次，所有智能体按同一套规范执行。" },
      { icon: MessageSquare, title: "聊天集成", body: "在飞书、钉钉、企业微信、Slack 等渠道 @ 智能体，直接在会话里建单并跟进。" },
    ],
    deployTitle: "按团队环境选择部署方式",
    deployLead: "无论是单机 Compose 还是现有 K8s 集群，都能以相同的配置模型运行。",
    deployOptions: [
      {
        icon: Terminal,
        title: "Docker Compose",
        tag: "单机 / 内网服务器",
        body: "一份编排文件拉起全部组件，适合中小团队快速上线与日常维护。",
        lines: ["docker compose -f docker-compose.selfhost.yml pull", "docker compose -f docker-compose.selfhost.yml up -d"],
      },
      {
        icon: Database,
        title: "Kubernetes (Helm)",
        tag: "集群 / 高可用",
        body: "通过 Helm Chart 部署到已有集群，配合 Ingress、持久化存储与滚动升级。",
        lines: ["helm install agent-workspace ./deploy/helm/multica -n multica", "kubectl -n multica get pods -w"],
      },
    ],
    deployNotes: [
      "内网镜像仓库与离线部署",
      "PostgreSQL 数据持久化与备份",
      "研发云 SSO / 邮箱登录",
      "自定义模型与编码 Agent 提供方",
    ],
    agentsLead: "不用学新的智能体。",
    agentsTitle: "直接用团队已经在用的。",
    agentsAll: "查看支持的全部编码 Agent",
    faqLabel: "常见问题",
    faqHeadline: "自托管部署问答。",
    faq: [
      {
        q: "数据和代码会离开内网吗？",
        a: "不会。工作台本体、任务数据、附件与执行日志都运行在自托管的服务器和数据库中。只有编码 Agent 调用模型时，会按你配置的模型提供方发送请求；可接入内网或私有化模型服务。",
      },
      {
        q: "支持哪些部署形态？",
        a: "提供 Docker Compose 单机编排与 Kubernetes Helm Chart 两种方式，均可使用自有镜像仓库在离线环境部署。数据库使用 PostgreSQL，建议为工作区数据配置持久化卷与定期备份。",
      },
      {
        q: "如何接入研发云账号与权限？",
        a: "可配置研发云 SSO 完成登录，并按工作区管理成员与角色。登录身份会自动同步为 Git 提交署名，仓库访问仍按当前用户在研发云中的权限过滤。",
      },
      {
        q: "智能体数量与并发有限制吗？",
        a: "没有人为限制。可连接多台开发机或服务器作为运行时，智能体并发与执行能力取决于自身硬件与模型服务配额。",
      },
      {
        q: "升级和回滚怎么做？",
        a: "Compose 方式拉取新镜像后重新 up -d；Kubernetes 方式执行 helm upgrade，必要时 helm rollback。数据库迁移随后端启动自动执行，升级前建议先备份数据库。",
      },
    ],
    ctaTitle: "部署完成，即可开始协作",
    ctaLead: "接入团队现有的编码 Agent，把第一个任务交给工作台。",
  },
  en: {
    eyebrow: "Self-hosted · Runs in your network",
    headline: "One private board for your team's coding agents.",
    lead: "Deploy on your own servers or intranet. Tasks, code, and execution logs stay on your infrastructure. Connect the coding tools your team already uses, with a human reviewing every handoff.",
    enter: "Open workspace",
    docs: "Deployment docs",
    badge: "Self-hosted · Full data control",
    terminalTitle: "Quick start · Docker Compose",
    terminalCopy: "Copy",
    terminalCopied: "Copied",
    terminalLines: [
      "# 1. Prepare config and start services",
      "cp .env.example .env && vi .env",
      "docker compose -f docker-compose.selfhost.yml up -d",
      "",
      "# 2. Check readiness",
      "curl -fsS http://localhost:8080/readyz",
      "",
      "✓ backend / frontend / postgres   running",
    ],
    highlights: [
      { icon: LockKeyhole, title: "Data stays internal", body: "Tasks, comments, attachments, and logs live in your own database." },
      { icon: Server, title: "Docker / Kubernetes", body: "Compose files and a Helm chart, with private registry and air-gapped support." },
      { icon: ShieldCheck, title: "Your identity provider", body: "SSO, email login, and workspace-scoped permissions." },
      { icon: Layers, title: "No artificial limits", body: "Agents, concurrency, and runtimes scale with your own hardware." },
    ],
    quickTitle: "Up and running in three steps",
    quickLead: "Configure, start, and connect a runtime — all inside your own environment.",
    steps: [
      {
        no: "01",
        title: "Configure environment",
        body: "Set JWT_SECRET, database, and mail settings, plus optional SSO and model providers.",
        code: "cp .env.example .env",
      },
      {
        no: "02",
        title: "Start services",
        body: "Bring up the backend, frontend, and PostgreSQL. Database migrations run automatically.",
        code: "docker compose -f docker-compose.selfhost.yml up -d",
      },
      {
        no: "03",
        title: "Connect a runtime",
        body: "Run one command on a dev machine to detect and register installed coding agents.",
        code: "multica daemon start",
      },
    ],
    featuresTitle: "Built for self-hosted engineering teams",
    featuresLead: "Full collaboration and automation, with deployment, data, and operations entirely under your control.",
    features: [
      { icon: ListChecks, title: "Shared task board", body: "People and agents pick up work, report progress, and hand off context in one place." },
      { icon: Bot, title: "Bring your own CLIs", body: "Auto-detect Antigravity, Claude Code, Codex, CodeBuddy, and more without changing workflows." },
      { icon: Workflow, title: "Workflows & review", body: "Assign an owner or agent to each state, with humans approving before code ships." },
      { icon: Clock, title: "Scheduled automations", body: "Triage, flaky tests, and dependency upgrades run in the background on a schedule." },
      { icon: Code2, title: "Team skills", body: "Document how your team does a task once; every agent follows the same playbook." },
      { icon: MessageSquare, title: "Chat integrations", body: "@ an agent from Feishu, DingTalk, WeCom, or Slack to create and track work." },
    ],
    deployTitle: "Choose the deployment that fits",
    deployLead: "Run the same configuration model on a single host or an existing Kubernetes cluster.",
    deployOptions: [
      {
        icon: Terminal,
        title: "Docker Compose",
        tag: "Single host / Intranet",
        body: "One compose file brings up every component for quick setup and simple maintenance.",
        lines: ["docker compose -f docker-compose.selfhost.yml pull", "docker compose -f docker-compose.selfhost.yml up -d"],
      },
      {
        icon: Database,
        title: "Kubernetes (Helm)",
        tag: "Cluster / HA",
        body: "Deploy with Helm into your cluster, using Ingress, persistent storage, and rolling upgrades.",
        lines: ["helm install agent-workspace ./deploy/helm/multica -n multica", "kubectl -n multica get pods -w"],
      },
    ],
    deployNotes: [
      "Private registry & air-gapped installs",
      "PostgreSQL persistence & backups",
      "SSO / email authentication",
      "Custom model & coding agent providers",
    ],
    agentsLead: "No new agents to learn.",
    agentsTitle: "Use the ones you already run.",
    agentsAll: "Browse all supported coding agents",
    faqLabel: "FAQ",
    faqHeadline: "Self-hosting questions.",
    faq: [
      {
        q: "Does any data leave our network?",
        a: "No. The workspace, tasks, attachments, and execution logs all run on your own servers and database. Coding agents only contact the model provider you configure, which can be an internal or private endpoint.",
      },
      {
        q: "Which deployment options are supported?",
        a: "Docker Compose for a single host and a Helm chart for Kubernetes. Both work with a private image registry in air-gapped environments. PostgreSQL stores all workspace data; configure a persistent volume and regular backups.",
      },
      {
        q: "How do we integrate SSO and permissions?",
        a: "Configure SSO for sign-in and manage members and roles per workspace. Repository access is scoped to each signed-in user's own credentials.",
      },
      {
        q: "Are there limits on agents or concurrency?",
        a: "No artificial limits. Connect multiple machines as runtimes; capacity depends on your hardware and model provider quota.",
      },
      {
        q: "How do upgrades and rollbacks work?",
        a: "Pull new images and re-run up -d for Compose, or helm upgrade / helm rollback for Kubernetes. Database migrations run automatically on backend start; back up the database before upgrading.",
      },
    ],
    ctaTitle: "Ready once your deployment is up",
    ctaLead: "Connect your coding agents and assign the first task.",
  },
};

const POPULAR_AGENTS = ["Antigravity", "Claude Code", "Codex", "Cursor", "GitHub Copilot", "OpenCode", "Hermes", "Qwen Code"];

function CodePanel({ lines, title, onCopy, copied, copyLabel, copiedLabel }: {
  lines: string[];
  title?: string;
  onCopy?: () => void;
  copied?: boolean;
  copyLabel?: string;
  copiedLabel?: string;
}) {
  return (
    <div className="overflow-hidden rounded-site-card border border-site-line-strong bg-site-inverse text-site-inverse-ink shadow-site-float">
      {title ? (
        <div className="flex items-center justify-between gap-3 border-b border-white/10 px-4 py-2.5">
          <div className="flex items-center gap-2 text-site-small text-site-inverse-muted">
            <span className="flex gap-1.5" aria-hidden>
              <span className="size-2 rounded-full bg-white/25" />
              <span className="size-2 rounded-full bg-white/25" />
              <span className="size-2 rounded-full bg-white/25" />
            </span>
            <span className="font-site-mono text-site-label uppercase">{title}</span>
          </div>
          {onCopy ? (
            <button
              type="button"
              onClick={onCopy}
              className={cn(
                "inline-flex items-center gap-1.5 rounded-site-control px-2 py-1 font-site-mono text-site-label text-site-inverse-muted transition-colors hover:bg-white/10 hover:text-site-inverse-ink",
                focusRing,
              )}
            >
              {copied ? <Check className="size-3" aria-hidden /> : <Copy className="size-3" aria-hidden />}
              {copied ? copiedLabel : copyLabel}
            </button>
          ) : null}
        </div>
      ) : null}
      <pre className="site-code overflow-x-auto p-4 font-site-mono text-site-small leading-relaxed">
        <code>
          {lines.map((line, i) => {
            const isComment = line.trimStart().startsWith("#");
            const isSuccess = line.trimStart().startsWith("✓");
            return (
              <span
                key={i}
                className={cn(
                  "block whitespace-pre",
                  isComment && "text-white/40",
                  isSuccess && "text-emerald-300",
                  !isComment && !isSuccess && "text-white/90",
                )}
              >
                {line || " "}
              </span>
            );
          })}
        </code>
      </pre>
    </div>
  );
}

function FaqItem({ question, answer }: { question: string; answer: string }) {
  const [open, setOpen] = useState(false);
  return (
    <div className={cn("rounded-site-card border bg-site-surface transition-colors", open ? "border-site-line-strong" : "border-site-line")}>
      <h3>
        <button
          type="button"
          aria-expanded={open}
          onClick={() => setOpen((v) => !v)}
          className={cn(
            "group flex w-full items-center justify-between gap-6 rounded-site-card px-5 py-4 text-left text-site-body text-site-ink",
            focusRing,
          )}
        >
          {question}
          <Plus
            aria-hidden
            className={cn(
              "size-4 shrink-0 text-site-muted transition-transform duration-200 group-hover:text-site-ink",
              open && "rotate-45",
            )}
          />
        </button>
      </h3>
      {open ? (
        <p className="-mt-1 px-5 pb-5 text-site-body text-site-muted">{answer}</p>
      ) : null}
    </div>
  );
}

function VisualFeatureCard({
  id,
  Visual,
  copy,
}: {
  id: string;
  Visual: ComponentType;
  copy: { title: string; body: string; alt: string };
}) {
  return (
    <div>
      <div role="img" aria-label={copy.alt} data-frost={id} className="site-frost aspect-[4/3] rounded-site-panel">
        <Visual />
      </div>
      <h3 className="mt-4 text-site-card text-site-ink">{copy.title}</h3>
      <p className="mt-site-stack max-w-[32rem] text-site-body text-site-muted">{copy.body}</p>
    </div>
  );
}

export function SelfHostedHome() {
  const { locale } = useLocale();
  const isZh = toLandingDictionaryLocale(locale) === "zh";
  const c = isZh ? COPY.zh : COPY.en;
  const visualCopy = isZh ? VISUAL_COPY.zh : VISUAL_COPY.en;
  const ctaHref = useDashboardCtaHref();
  const docsHref = docsHrefForLocale(locale);
  const [copied, setCopied] = useState(false);

  const copyCommand = () => {
    const text = c.terminalLines.filter((l) => !l.trimStart().startsWith("#") && !l.startsWith("✓")).join("\n");
    navigator.clipboard?.writeText(text).then(() => {
      setCopied(true);
      setTimeout(() => setCopied(false), 1800);
    }).catch(() => {});
  };

  return (
    <SitePage>
      {/* Hero */}
      <section className="pt-site-hero pb-site-section">
        <Container className="max-w-site-wide">
          <Eyebrow className="inline-flex items-center gap-2 rounded-site-control border border-site-line bg-site-surface px-3 py-1 uppercase">
            <span className="size-1.5 rounded-full bg-emerald-500" aria-hidden />
            {c.eyebrow}
          </Eyebrow>
          <h1 className="mt-5 max-w-[22ch] font-site-display text-site-heading text-site-ink text-balance">
            {c.headline}
          </h1>
          <p className="mt-4 max-w-[42rem] text-site-body text-site-muted text-pretty">{c.lead}</p>
          <div className="mt-7 flex flex-wrap gap-2.5">
            <Link href={ctaHref} className={actionClassName("primary", "lg")}>
              {c.enter}
              <ArrowRight className="size-4" aria-hidden />
            </Link>
            <a href={docsHref} className={actionClassName("secondary", "lg")}>
              {c.docs}
              <ArrowUpRight className="size-4" aria-hidden />
            </a>
          </div>
          <div className="mt-10 grid items-start gap-6 lg:grid-cols-[minmax(0,1.1fr)_minmax(0,0.9fr)] lg:gap-10">
            <CodePanel
              title={c.terminalTitle}
              lines={c.terminalLines}
              onCopy={copyCommand}
              copied={copied}
              copyLabel={c.terminalCopy}
              copiedLabel={c.terminalCopied}
            />
            <div className="grid gap-3 sm:grid-cols-2 lg:grid-cols-1">
              {c.highlights.map(({ icon: Icon, title, body }) => (
                <div
                  key={title}
                  className="flex items-start gap-3 rounded-site-card border border-site-line bg-site-surface p-4"
                >
                  <Icon className="mt-0.5 size-4 shrink-0 text-site-ink" aria-hidden />
                  <div>
                    <p className="text-site-small font-medium text-site-ink">{title}</p>
                    <p className="mt-1 text-site-small text-site-muted">{body}</p>
                  </div>
                </div>
              ))}
            </div>
          </div>
        </Container>
        <Container className="mt-10 max-w-site-wide lg:mt-12">
          <HeroDemo />
        </Container>
      </section>

      {/* Quick start */}
      <Section>
        <Container>
          <SectionHeader eyebrow="01 / QUICK START" title={c.quickTitle} lead={c.quickLead} />
          <div className="mt-site-block grid gap-site-grid-col md:grid-cols-3">
            {c.steps.map((step) => (
              <div key={step.no} className="flex flex-col rounded-site-card border border-site-line bg-site-surface p-6">
                <span className="font-site-mono text-site-label text-site-muted tabular-nums">{step.no}</span>
                <h3 className="mt-4 text-site-card text-site-ink">{step.title}</h3>
                <p className="mt-site-stack text-site-body text-site-muted">{step.body}</p>
                <div className="mt-auto pt-5">
                  <code className="block overflow-x-auto rounded-site-inner border border-site-line bg-site-sunken px-3 py-2 font-site-mono text-site-label text-site-ink">
                    {step.code}
                  </code>
                </div>
              </div>
            ))}
          </div>
        </Container>
      </Section>

      {/* Product visuals */}
      <Section>
        <Container>
          <SectionHeader eyebrow="02 / CAPABILITIES" title={visualCopy.title} />
          <div className="mt-site-block grid gap-x-site-grid-col gap-y-site-grid-row md:grid-cols-2">
            {VISUAL_FEATURES.slice(0, 2).map(({ id, visual: Visual }) => (
              <VisualFeatureCard key={id} id={id} Visual={Visual} copy={visualCopy.items[id]} />
            ))}
          </div>
          <div className="mt-site-grid-row grid gap-x-site-grid-col gap-y-site-grid-row md:grid-cols-3">
            {VISUAL_FEATURES.slice(2).map(({ id, visual: Visual }) => (
              <VisualFeatureCard key={id} id={id} Visual={Visual} copy={visualCopy.items[id]} />
            ))}
          </div>
        </Container>
      </Section>

      {/* Deployment options */}
      <Section>
        <Container>
          <SectionHeader eyebrow="03 / DEPLOYMENT" title={c.deployTitle} lead={c.deployLead} />
          <div className="mt-site-block grid gap-site-grid-col md:grid-cols-2">
            {c.deployOptions.map(({ icon: Icon, title, tag, body, lines }) => (
              <div key={title} className="flex flex-col rounded-site-card border border-site-line bg-site-surface p-6">
                <div className="flex items-center justify-between gap-3">
                  <span className="inline-flex items-center gap-2 text-site-card text-site-ink">
                    <Icon className="size-4" aria-hidden />
                    {title}
                  </span>
                  <span className="rounded-site-control border border-site-line bg-site-sunken px-2.5 py-1 font-site-mono text-site-label text-site-muted">
                    {tag}
                  </span>
                </div>
                <p className="mt-site-stack text-site-body text-site-muted">{body}</p>
                <div className="mt-auto pt-5">
                  <CodePanel lines={lines} />
                </div>
              </div>
            ))}
          </div>
          <ul className="mt-site-block grid gap-3 border-t border-site-rule pt-site-block sm:grid-cols-2 lg:grid-cols-4">
            {c.deployNotes.map((note) => (
              <li key={note} className="flex items-center gap-2 text-site-small text-site-ink-secondary">
                <CheckCircle2 className="size-4 shrink-0 text-site-ink" aria-hidden />
                {note}
              </li>
            ))}
          </ul>
        </Container>
      </Section>

      {/* Supported agents */}
      <Section>
        <Container>
          <h2 className="max-w-[44rem] font-site-display text-site-heading text-balance">
            <span className="block text-site-muted">{c.agentsLead}</span>
            <span className="block text-site-ink">{c.agentsTitle}</span>
          </h2>
          <ul className="mt-site-block grid grid-cols-2 gap-y-8 md:grid-cols-4 md:gap-y-10">
            {POPULAR_AGENTS.map((name, index) => {
              const provider = HERO_PROVIDERS.find((p) => p.name === name);
              if (!provider) return null;
              const { Mark, size } = provider;
              return (
                <li
                  key={name}
                  className={cn(
                    "flex flex-col gap-6 border-site-line px-4 md:px-5",
                    index % 2 === 1 && "border-l",
                    index % 4 !== 0 && "md:border-l",
                    index % 4 === 2 && "max-md:border-l-0",
                  )}
                >
                  <span className="flex size-7 items-center text-site-muted">
                    <Mark className={size ?? "size-6"} />
                  </span>
                  <span className="text-site-body text-site-muted">{name}</span>
                </li>
              );
            })}
          </ul>
          <a href={`${docsHref}/providers`} className={actionClassName("ghost", "md") + " mt-8 ml-1"}>
            {c.agentsAll}
            <ArrowUpRight className="size-4" aria-hidden />
          </a>
        </Container>
      </Section>

      {/* FAQ */}
      <Section id="faq">
        <Container className="flex flex-col items-center">
          <SectionHeader eyebrow={c.faqLabel} title={c.faqHeadline} className="text-center" />
          <div className="mt-site-block flex w-full max-w-[48rem] flex-col gap-2">
            {c.faq.map((item) => (
              <FaqItem key={item.q} question={item.q} answer={item.a} />
            ))}
          </div>
        </Container>
      </Section>

      <Section className="py-0">
        <Container className="flex flex-col items-center pt-24 pb-16 text-center lg:pt-30 lg:pb-20">
          <h2 className="max-w-[16ch] font-site-display text-site-display text-site-ink text-balance">{c.ctaTitle}</h2>
          <p className="mt-4 max-w-[30rem] text-site-body text-site-muted text-balance">{c.ctaLead}</p>
          <div className="mt-8 flex flex-wrap justify-center gap-2.5">
            <Link href={ctaHref} className={actionClassName("primary", "lg")}>
              {c.enter}
              <ArrowRight className="size-4" aria-hidden />
            </Link>
            <a href={docsHref} className={actionClassName("secondary", "lg")}>
              {c.docs}
              <ArrowUpRight className="size-4" aria-hidden />
            </a>
          </div>
        </Container>
      </Section>
    </SitePage>
  );
}
