import { Quote } from "lucide-react";
import type { Citation } from "../types";
import { hostOf, safeHttpUrl, truncate } from "../utils";
import { ProviderChip } from "./Badges";
import { CopyButton } from "./CopyButton";
import { Markdown } from "./Markdown";

type AnswerCardProps = {
  answer?: string;
  citations?: Citation[];
  providerUsed?: string;
  showCitations?: boolean;
  title?: string;
};

export function AnswerCard({
  answer,
  citations,
  providerUsed,
  showCitations = false,
  title = "Answer",
}: AnswerCardProps) {
  const hasAnswer = Boolean(answer && answer.trim());
  const visibleCitations = showCitations && citations ? citations : [];
  if (!hasAnswer && visibleCitations.length === 0) return null;

  return (
    <section className="answer-card" aria-label={title}>
      <div className="answer-card__head">
        <div className="answer-card__label">
          <span className="answer-card__icon" aria-hidden="true">
            <Quote />
          </span>
          <h2 className="answer-card__title">{title}</h2>
          {providerUsed ? (
            providerUsed.includes("(") || providerUsed.includes("+") ? (
              <span className="chip chip--outline">{providerUsed}</span>
            ) : (
              <ProviderChip name={providerUsed} />
            )
          ) : null}
        </div>
        {hasAnswer ? <CopyButton value={answer ?? ""} label="Copy answer" /> : null}
      </div>

      {hasAnswer ? <Markdown>{answer ?? ""}</Markdown> : null}

      {visibleCitations.length > 0 ? (
        <ol className="answer-citations" aria-label="Answer citations">
          {visibleCitations.map((citation, index) => {
            const href = safeHttpUrl(citation.url);
            const label = citation.title || hostOf(citation.url);
            return (
              <li key={`${citation.url}-${index}`}>
                {href ? (
                  <a
                    className="citation-chip"
                    href={href}
                    target="_blank"
                    rel="noopener noreferrer nofollow"
                    title={label}
                  >
                    <span className="citation-chip__index">{index + 1}</span>
                    <span className="truncate">{truncate(label, 46)}</span>
                  </a>
                ) : (
                  <span className="citation-chip">
                    <span className="citation-chip__index">{index + 1}</span>
                    <span className="truncate">{label}</span>
                  </span>
                )}
              </li>
            );
          })}
        </ol>
      ) : null}
    </section>
  );
}
