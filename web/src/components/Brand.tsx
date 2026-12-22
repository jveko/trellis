export function BrandMark() {
  return (
    <span className="brand-mark" aria-hidden="true">
      <svg viewBox="0 0 24 24" fill="none">
        <path
          d="M6 5v14M12 3.8v16.4M18 5v14M4.4 9h15.2M4.4 15h15.2"
          stroke="currentColor"
          strokeWidth="2.1"
          strokeLinecap="round"
        />
      </svg>
    </span>
  );
}

export function BrandLockup({ suffix = true }: { suffix?: boolean }) {
  return (
    <span className="brand">
      <BrandMark />
      <span className="brand-name">Trellis{suffix ? <span>Console</span> : null}</span>
    </span>
  );
}

export function LatticeArt() {
  return (
    <svg
      className="auth-art__lattice"
      viewBox="0 0 420 420"
      fill="none"
      aria-hidden="true"
      focusable="false"
    >
      <g stroke="currentColor" strokeWidth="1.5" opacity="0.55">
        <path d="M80 30v360M170 20v380M260 30v360M350 20v380" />
        <path d="M40 110h350M30 200h360M40 290h350M60 370h300" />
      </g>
      <g stroke="currentColor" strokeWidth="2.4" strokeLinecap="round">
        <path d="M40 200c48-58 92-58 130 0s82 58 130 0 74-58 110 0" />
        <path d="M40 110c42-42 84-42 126 0s84 42 126 0 68-42 102 0" opacity="0.4" />
      </g>
      <g fill="#c7ef7f">
        <circle cx="170" cy="156" r="5" />
        <circle cx="180" cy="246" r="4" />
        <circle cx="260" cy="150" r="4" />
        <circle cx="170" cy="110" r="3" />
        <circle cx="350" cy="290" r="3" />
      </g>
      <g fill="#f2efe6">
        <circle cx="40" cy="200" r="4" />
        <circle cx="170" cy="200" r="3.5" />
        <circle cx="300" cy="200" r="4.5" />
        <circle cx="350" cy="110" r="3" />
      </g>
    </svg>
  );
}
