import {
  createHashHistory,
  createRootRoute,
  createRoute,
  createRouter,
  lazyRouteComponent,
  redirect,
} from "@tanstack/react-router";
import { AppShell } from "./components/AppShell";
import { NotFoundView } from "./views/NotFoundView";
import {
  validateExtractSearch,
  validateRouteSearch,
  validateSearchRouteSearch,
} from "./routeSearch";

const SearchView = lazyRouteComponent(() => import("./views/SearchView"), "SearchView");
const ExtractView = lazyRouteComponent(() => import("./views/ExtractView"), "ExtractView");
const ResearchView = lazyRouteComponent(() => import("./views/ResearchView"), "ResearchView");
const MapView = lazyRouteComponent(() => import("./views/MapView"), "MapView");
const RouteView = lazyRouteComponent(() => import("./views/RouteView"), "RouteView");
const ProvidersView = lazyRouteComponent(() => import("./views/ProvidersView"), "ProvidersView");
const TokensView = lazyRouteComponent(() => import("./views/TokensView"), "TokensView");

const rootRoute = createRootRoute({
  component: AppShell,
  notFoundComponent: NotFoundView,
});

const indexRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/",
  beforeLoad: () => {
    throw redirect({ to: "/search", replace: true });
  },
});

const searchRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/search",
  validateSearch: validateSearchRouteSearch,
  component: SearchView,
});

const extractRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/extract",
  validateSearch: validateExtractSearch,
  component: ExtractView,
});

const researchRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/research",
  component: ResearchView,
});

const mapRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/map",
  component: MapView,
});

const routeExplanationRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/route",
  validateSearch: validateRouteSearch,
  component: RouteView,
});

const providersRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/providers",
  component: ProvidersView,
});

const tokensRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/tokens",
  component: TokensView,
});

const routeTree = rootRoute.addChildren([
  indexRoute,
  searchRoute,
  extractRoute,
  researchRoute,
  mapRoute,
  routeExplanationRoute,
  providersRoute,
  tokensRoute,
]);

export const router = createRouter({
  routeTree,
  history: createHashHistory(),
  defaultPreload: false,
  scrollRestoration: false,
});

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}
