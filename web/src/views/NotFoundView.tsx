import { Compass } from "lucide-react";

export function NotFoundView() {
  return (
    <div className="view not-found-view">
      <div className="empty-stage empty-stage--plain not-found">
        <div className="empty-stage__head">
          <span className="empty-stage__icon" aria-hidden="true">
            <Compass />
          </span>
          <div>
            <h1 className="empty-stage__title">That view does not exist</h1>
            <p className="empty-stage__text">
              The console only has Search, Extract, Research, Map, Route, Providers, and API
              tokens. Pick one from the sidebar.
            </p>
          </div>
        </div>
        <div>
          <a className="btn btn--primary" href="#/search">
            Go to Search
          </a>
        </div>
      </div>
    </div>
  );
}
